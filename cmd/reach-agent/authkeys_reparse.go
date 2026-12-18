package main

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Only accept unambiguous drive-absolute names. Each NT open after the
// volume root must consume exactly one component, never an NT namespace,
// stream, relative path, or an alias with a trailing space/dot.
func windowsKeyParts(path string) ([]string, error) {
	path = strings.ReplaceAll(path, "/", `\`)
	if len(path) < 4 || !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", rune(path[0])) || path[1:3] != `:\` || !utf8.ValidString(path) {
		return nil, fmt.Errorf("expected a local absolute key path")
	}
	parts := strings.Split(path[3:], `\`)
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, ":\x00") || strings.HasSuffix(p, ".") || strings.HasSuffix(p, " ") {
			return nil, fmt.Errorf("ambiguous key path component %q", p)
		}
	}
	switch strings.ToLower(parts[len(parts)-1]) {
	case "authorized_keys", "administrators_authorized_keys":
		return parts, nil
	default:
		return nil, fmt.Errorf("unexpected Windows key file name")
	}
}
