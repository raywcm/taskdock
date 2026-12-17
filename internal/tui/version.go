package tui

import (
	"strconv"
	"strings"
)

func parseVersion(value string) ([]int, bool) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "v")
	if i := strings.IndexAny(value, "-+ "); i >= 0 {
		value = value[:i]
	}
	if value == "" {
		return nil, false
	}
	parts := strings.Split(value, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, false
	}
	version := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, false
		}
		version[i] = n
	}
	return version, true
}

func versionOutdated(current, latest string) bool {
	cur, ok := parseVersion(current)
	if !ok {
		return false
	}
	available, ok := parseVersion(latest)
	if !ok {
		return false
	}
	for i := 0; i < max(len(cur), len(available)); i++ {
		var c, l int
		if i < len(cur) {
			c = cur[i]
		}
		if i < len(available) {
			l = available[i]
		}
		if l != c {
			return l > c
		}
	}
	return false
}
