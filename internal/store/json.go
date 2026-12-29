// Package store provides versioned JSON snapshots. File-level atomic replacement
// prevents torn reads; the service serializes catalog mutations with Lock while
// the owning broker holds its own exclusive lock for runtime updates.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/raywcm/taskdock/internal/task"
)

type JSON struct {
	root    string
	rootDev uint64
	rootIno uint64
}

func Open(root string) (*JSON, error) {
	if !filepath.IsAbs(root) {
		return nil, errors.New("state directory must be absolute")
	}
	if err := privateDir(root); err != nil {
		return nil, err
	}
	if err := privateDir(filepath.Join(root, "tasks")); err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(canonical)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("cannot inspect state directory: %s", canonical)
	}
	return &JSON{root: canonical, rootDev: uint64(stat.Dev), rootIno: uint64(stat.Ino)}, nil
}

func (s *JSON) verifyRoot() error {
	info, err := os.Lstat(s.root)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("state directory must not be a symlink: %s", s.root)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("directory must be private (0700) and not a symlink: %s", s.root)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("directory belongs to another user: %s", s.root)
	}
	if s.rootIno != 0 && (uint64(stat.Dev) != s.rootDev || uint64(stat.Ino) != s.rootIno) {
		return fmt.Errorf("state directory was replaced: %s", s.root)
	}
	return nil
}

func privateDir(dir string) error {
	created := false
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		created = true
	}
	if created {
		// Override restrictive umask (e.g. 0777/0200) on newly created state dirs.
		_ = os.Chmod(dir, 0700)
	}
	return checkPrivateDir(dir)
}
func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("directory must be private (0700) and not a symlink: %s", dir)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("directory must be private (0700) and not a symlink: %s", dir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("directory belongs to another user: %s", dir)
	}
	return nil
}

func cleanupStalePending(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".pending-") {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		_ = os.Remove(full)
	}
}

func (s *JSON) taskDir(id task.ID) (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	return filepath.Join(s.root, "tasks", string(id)), nil
}

// Create reserves an immutable ID. Name uniqueness belongs to the service
// catalog transaction. List skips incomplete directories left by an interrupted create.
func (s *JSON) Create(ctx context.Context, spec task.Spec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.verifyRoot(); err != nil {
		return err
	}
	if err := spec.Validate(); err != nil {
		return err
	}
	dir, err := s.taskDir(spec.ID)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0700)
	if err := writeJSON(filepath.Join(dir, "spec.json"), spec); err != nil {
		// Remove only an empty reservation. A directory-sync error can occur
		// after spec.json was published, in which case the record must stay.
		_ = os.Remove(dir)
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte(spec.Name+"\n"), 0600); err == nil {
		_ = os.Chmod(filepath.Join(dir, "name"), 0600)
	}
	return nil
}

type MetadataError struct {
	Path string
	Err  error
}

func (e *MetadataError) Error() string     { return fmt.Sprintf("invalid metadata %s: %v", e.Path, e.Err) }
func (e *MetadataError) Unwrap() error     { return e.Err }
func (e *MetadataError) ErrorCode() string { return "invalid_metadata" }

func (s *JSON) Load(ctx context.Context, id task.ID) (task.Record, error) {
	var record task.Record
	if err := ctx.Err(); err != nil {
		return record, err
	}
	dir, err := s.taskDir(id)
	if err != nil {
		return record, err
	}
	if err := checkPrivateDir(dir); err != nil {
		return record, err
	}
	specPath := filepath.Join(dir, "spec.json")
	if err := readJSON(specPath, &record.Spec); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return record, err
		}
		return record, &MetadataError{Path: specPath, Err: err}
	}
	if err := record.Spec.ValidateStored(); err != nil {
		return record, &MetadataError{Path: specPath, Err: err}
	}
	if record.Spec.ID != id {
		return record, &MetadataError{Path: specPath, Err: errors.New("spec ID does not match its directory")}
	}
	runtimePath := filepath.Join(dir, "runtime.json")
	var runtime task.Runtime
	if err := readJSON(runtimePath, &runtime); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return record, nil
		}
		return record, &MetadataError{Path: runtimePath, Err: err}
	}
	if err := s.verifyRoot(); err != nil {
		return record, err
	}
	if err := runtime.Validate(); err != nil {
		return record, &MetadataError{Path: runtimePath, Err: err}
	}
	if runtime.TaskID != id {
		return record, &MetadataError{Path: runtimePath, Err: errors.New("runtime task ID mismatch")}
	}
	record.Runtime = &runtime
	return record, nil
}

func (s *JSON) List(ctx context.Context) ([]task.Record, error) {
	records, _, err := s.ListWithWarnings(ctx)
	return records, err
}

// ListWithWarnings keeps readable records available when saved ordering is unusable.
func (s *JSON) ListWithWarnings(ctx context.Context) ([]task.Record, []error, error) {
	records, warnings, err := s.listByCreation(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := s.applyOrder(records); err != nil {
		warnings = append(warnings, fmt.Errorf("using creation order because order.json could not be applied: %w", err))
	}
	return records, warnings, nil
}

func (s *JSON) listByCreation(ctx context.Context) ([]task.Record, []error, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "tasks"))
	if err != nil {
		return nil, nil, err
	}
	records := make([]task.Record, 0, len(entries))
	var warnings []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !entry.IsDir() {
			continue
		}
		id := task.ID(entry.Name())
		if err := id.Validate(); err != nil {
			continue
		}
		record, err := s.Load(ctx, id)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			// One unreadable task must not take the whole listing down: a
			// half-written spec.json would otherwise leave every command,
			// including delete, failing with no way to clean up.
			warnings = append(warnings, fmt.Errorf("skipping unreadable task %s: %w", id, err))
			continue
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Spec.CreatedAt.Equal(records[j].Spec.CreatedAt) {
			return records[i].Spec.ID < records[j].Spec.ID
		}
		return records[i].Spec.CreatedAt.Before(records[j].Spec.CreatedAt)
	})
	return records, warnings, nil
}

// SaveRuntime requires exclusive ownership of the task's broker lock.
func (s *JSON) SaveRuntime(ctx context.Context, runtime task.Runtime) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.verifyRoot(); err != nil {
		return err
	}
	if err := runtime.Validate(); err != nil {
		return err
	}
	dir, err := s.taskDir(runtime.TaskID)
	if err != nil {
		return err
	}
	var spec task.Spec
	if err := readJSON(filepath.Join(dir, "spec.json"), &spec); err != nil {
		return err
	}
	if spec.ID != runtime.TaskID {
		return errors.New("runtime task ID mismatch")
	}
	return writeJSON(filepath.Join(dir, "runtime.json"), runtime)
}

func readJSON(name string, value any) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("metadata file must not be a symlink: %s", name)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("metadata file is not a regular file: %s", name)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("metadata file must be private (0600): %s", name)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("metadata file belongs to another user: %s", name)
	}
	if info.Size() > 1<<20 {
		return fmt.Errorf("metadata file exceeds 1 MiB: %s", name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// Temp file and destination share a directory: fsync -> rename -> directory
// fsync. If directory sync fails after rename, report the ambiguous durability
// result; do not silently claim success or roll back the already visible file.
func writeJSON(name string, value any) error {
	if err := checkPrivateDir(filepath.Dir(name)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > 1<<20 {
		return errors.New("metadata exceeds 1 MiB")
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".pending-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, name); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
