package adapter

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"envkernel.io/kernel/pkg/contract"
)

const (
	maxReadParamKeys       = 8
	maxReadParamValueBytes = 128
)

func sanitizeReadParamToken(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c < 0x20 || c == 0x7f || c == '<' || c == '>':
			continue
		default:
			b.WriteByte(c)
		}
	}
	s := strings.TrimSpace(b.String())
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// formatSanitizedReadParams renders allowlisted ReadTool parameters purely as
// bounded, sanitized query metadata. Params are NEVER used to construct or
// select filesystem paths.
func formatSanitizedReadParams(params map[string]string) (string, string) {
	if len(params) == 0 {
		return "", ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var dataLines []string
	var sumParts []string
	for _, k := range keys {
		if len(dataLines) >= maxReadParamKeys {
			break
		}
		sk := sanitizeReadParamToken(k, 64)
		sv := sanitizeReadParamToken(params[k], maxReadParamValueBytes)
		if sk == "" || sv == "" {
			continue
		}
		dataLines = append(dataLines, fmt.Sprintf("%s=%s", sk, sv))
		sumParts = append(sumParts, fmt.Sprintf("%s=%s", sk, sv))
	}
	if len(dataLines) == 0 {
		return "", ""
	}
	return "--- query params ---\n" + strings.Join(dataLines, "\n") + "\n\n", " params=[" + strings.Join(sumParts, ",") + "]"
}

var _ contract.ReadToolAdapter = Activities{}

func ensureWithinRoot(absRoot, realRoot, candidate string) (string, string, error) {
	absTarget, err := filepath.Abs(candidate)
	if err != nil {
		return "", "", fmt.Errorf("resolve path %q: %w", candidate, err)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("path %q escapes readRoot", candidate)
	}
	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return "", "", fmt.Errorf("resolve symlink for %q: %w", candidate, err)
	}
	realRel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) || filepath.IsAbs(realRel) {
		return "", "", fmt.Errorf("path %q escapes readRoot via symlink", candidate)
	}
	return realTarget, filepath.ToSlash(rel), nil
}

func resolveReadGroupDirs(group string) (string, []string, error) {
	switch strings.ToLower(strings.TrimSpace(group)) {
	case "config", "read-config", "sre-read-config":
		return "config", []string{"config", "docs"}, nil
	case "logs", "read-logs", "sre-read-logs":
		return "logs", []string{"logs"}, nil
	default:
		return "", nil, fmt.Errorf("unsupported read group %q", group)
	}
}

// Read returns a bounded, digest-stamped snapshot of a restricted file set
// beneath ToolConfig["readRoot"]. It never modifies files and rejects any
// path traversal or symlink escape.
func (Activities) Read(_ context.Context, in contract.Input, step contract.StepSpec) (contract.ReadResult, error) {
	cfg := step.ToolConfig
	if len(cfg) == 0 {
		cfg = in.ToolConfig
	}
	readRoot := strings.TrimSpace(cfg["readRoot"])
	if readRoot == "" {
		return contract.ReadResult{}, fmt.Errorf("toolConfig.readRoot is required")
	}
	absRoot, err := filepath.Abs(readRoot)
	if err != nil {
		return contract.ReadResult{}, fmt.Errorf("resolve readRoot: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return contract.ReadResult{}, fmt.Errorf("readRoot unavailable: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return contract.ReadResult{}, fmt.Errorf("readRoot %q is not a readable directory", readRoot)
	}

	type readEntry struct {
		rel  string
		path string
	}
	var (
		groupLabel string
		entries    []readEntry
	)

	if rawFiles := strings.TrimSpace(cfg["readFiles"]); rawFiles != "" {
		groupLabel = "files"
		seen := make(map[string]struct{})
		for _, part := range strings.Split(rawFiles, ",") {
			relInput := strings.TrimSpace(part)
			if relInput == "" || filepath.IsAbs(relInput) {
				return contract.ReadResult{}, fmt.Errorf("invalid readFiles entry %q", part)
			}
			clean := filepath.Clean(relInput)
			if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return contract.ReadResult{}, fmt.Errorf("readFiles entry %q escapes readRoot", part)
			}
			realTarget, relSlash, err := ensureWithinRoot(absRoot, realRoot, filepath.Join(absRoot, clean))
			if err != nil {
				return contract.ReadResult{}, err
			}
			fi, err := os.Stat(realTarget)
			if err != nil {
				return contract.ReadResult{}, fmt.Errorf("stat %q: %w", relSlash, err)
			}
			if !fi.Mode().IsRegular() {
				return contract.ReadResult{}, fmt.Errorf("readFiles entry %q is not a regular file", relSlash)
			}
			if _, dup := seen[relSlash]; !dup {
				seen[relSlash] = struct{}{}
				entries = append(entries, readEntry{rel: relSlash, path: realTarget})
			}
		}
	} else {
		group := strings.TrimSpace(cfg["readGroup"])
		if group == "" {
			group = strings.TrimSpace(step.Ref)
		}
		if group == "" {
			group = strings.TrimSpace(step.Name)
		}
		var subdirs []string
		groupLabel, subdirs, err = resolveReadGroupDirs(group)
		if err != nil {
			return contract.ReadResult{}, err
		}
		seen := make(map[string]struct{})
		for _, sub := range subdirs {
			subPath := filepath.Join(absRoot, sub)
			if _, statErr := os.Lstat(subPath); os.IsNotExist(statErr) {
				continue
			} else if statErr != nil {
				return contract.ReadResult{}, statErr
			}
			if _, _, err := ensureWithinRoot(absRoot, realRoot, subPath); err != nil {
				return contract.ReadResult{}, err
			}
			if err := filepath.WalkDir(subPath, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.Type()&fs.ModeSymlink != 0 {
					realTarget, relSlash, err := ensureWithinRoot(absRoot, realRoot, p)
					if err != nil {
						return err
					}
					fi, err := os.Stat(realTarget)
					if err != nil {
						return err
					}
					if fi.Mode().IsRegular() {
						if _, dup := seen[relSlash]; !dup {
							seen[relSlash] = struct{}{}
							entries = append(entries, readEntry{rel: relSlash, path: realTarget})
						}
					}
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if !d.Type().IsRegular() {
					return nil
				}
				realTarget, relSlash, err := ensureWithinRoot(absRoot, realRoot, p)
				if err != nil {
					return err
				}
				if _, dup := seen[relSlash]; !dup {
					seen[relSlash] = struct{}{}
					entries = append(entries, readEntry{rel: relSlash, path: realTarget})
				}
				return nil
			}); err != nil {
				return contract.ReadResult{}, err
			}
		}
	}

	if len(entries) == 0 {
		return contract.ReadResult{}, fmt.Errorf("no readable files found for group %q", groupLabel)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })

	var b strings.Builder
	paramHeader, paramSummary := formatSanitizedReadParams(in.Params)
	if paramHeader != "" {
		b.WriteString(paramHeader)
	}
	relPaths := make([]string, 0, len(entries))
	for i, e := range entries {
		data, err := os.ReadFile(e.path)
		if err != nil {
			return contract.ReadResult{}, fmt.Errorf("read %s: %w", e.rel, err)
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "--- file: %s ---\n", e.rel)
		b.Write(data)
		if len(data) == 0 || data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
		relPaths = append(relPaths, e.rel)
	}
	payload := b.String()
	return contract.ReadResult{
		Summary:   fmt.Sprintf("read %s group (%d files, %d bytes): %s%s", groupLabel, len(relPaths), len(payload), strings.Join(relPaths, ", "), paramSummary),
		Data:      payload,
		Digest:    contract.BytesDigest([]byte(payload)),
		SourceURI: fmt.Sprintf("file://%s/%s", filepath.Base(absRoot), groupLabel),
	}, nil
}
