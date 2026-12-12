package agent

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"bqagent/internal/turn"
)

// Recognize explicit output directives, not every filename in the conversation.
// In particular, a source file in "transcribe INPUT into OUTPUT" is not a deliverable.
var (
	outputClause      = regexp.MustCompile(`[\n;；。！？!?]+|\.[ \t]+`)
	outputVerb        = regexp.MustCompile(`(?i)^(?:output(?: file| path)?|deliverable|目标文件|输出文件|交付文件)\s*[:：]|^(?:(?:please|then|you must|you should|you need to|your (?:task|goal) is to)\s+)*(?:(write|create|save|produce|generate|export|output|render|deliver)|(transcribe|convert))\b|^(?:请)?(?:(写出|写入|生成|创建|导出|保存|输出)|(?:将|把))`)
	outputDestination = regexp.MustCompile(`(?i)(?:\b(?:to|into|at|as|named|called)\s+|(?:写入|保存为|保存到|输出到|导出为|至|到|为)\s*)$`)
	outputNoun        = regexp.MustCompile(`(?i)^(?:(?:a|an|the)\s+)?(?:[\w-]+\s+){0,3}(?:file|output|report|score)\b\s*[:：]?\s*$`)
	outputPath        = regexp.MustCompile("`[^`\n]+`|\"[^\"\n]+\"|'[^'\n]+'|[A-Za-z0-9_./\\\\-]+\\.[A-Za-z0-9]+")
	fileExtension     = regexp.MustCompile(`^\.[A-Za-z0-9]+$`)
)

func requestLines(text string) []string {
	var lines []string
	var fence string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			if fence == "" {
				fence = line[:3]
			} else if strings.HasPrefix(line, fence) {
				fence = ""
			}
			continue
		}
		if fence != "" || line == "" || strings.HasPrefix(line, ">") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

func requestedOutputPaths(text string) []string {
	var paths []string
	for _, line := range requestLines(text) {
		for _, clause := range outputClause.Split(strings.TrimLeft(line, "- *\t"), -1) {
			clause = strings.TrimSpace(clause)
			verb := outputVerb.FindStringSubmatchIndex(clause)
			if verb == nil {
				continue
			}
			needsDestination := verb[4] >= 0
			rest := clause[verb[1]:]
			for _, match := range outputPath.FindAllStringIndex(rest, -1) {
				prefix := rest[:match[0]]
				direct := strings.TrimSpace(prefix) == "" || outputNoun.MatchString(strings.TrimSpace(prefix))
				if (needsDestination || !direct) && !outputDestination.MatchString(prefix) {
					continue
				}
				path := strings.Trim(rest[match[0]:match[1]], "`\"'")
				if !fileExtension.MatchString(filepath.Ext(path)) || strings.ContainsAny(path, "*?<>|${}") || strings.HasPrefix(path, "~") || strings.Contains(path, "://") {
					continue
				}
				// Only literal file paths, not the first half of a URL, glob, or suffix pattern.
				if i := match[1]; i < len(rest) && strings.ContainsRune("/*?${}", rune(rest[i])) {
					continue
				}
				if !slices.Contains(paths, path) {
					paths = append(paths, path)
				}
			}
		}
	}
	return paths
}

func (a *Agent) checkRequestedOutputFiles(ctx context.Context) error {
	state := turnRun(ctx)
	if state == nil || state.outcome.TaskRelation == turn.SideQuestion || a.workspaceRoot == "" {
		return nil
	}
	state.mu.Lock()
	request := state.latestUser
	state.mu.Unlock()
	return checkOutputFiles(ctx, a.workspaceRoot, requestedOutputPaths(request))
}

// Check artifacts at the user's path, never a substitute named in a summary or
// final response. Do not interpret a well-formed file as semantic verification.
func checkOutputFiles(ctx context.Context, workspace string, paths []string) error {
	if len(paths) == 0 || workspace == "" {
		return nil
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	var root *os.Root
	for _, path := range paths {
		name := filepath.Clean(path)
		if filepath.IsAbs(name) {
			name, err = filepath.Rel(workspace, name)
			if err != nil {
				continue
			}
		}
		if !filepath.IsLocal(name) {
			continue
		} // Never inspect files outside the workspace.
		if err := ctx.Err(); err != nil {
			return err
		}
		if root == nil {
			root, err = os.OpenRoot(workspace)
			if err != nil {
				return fmt.Errorf("open workspace: %w", err)
			}
			defer root.Close()
		}
		if err := checkOutputFile(ctx, root, name); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

func checkOutputFile(ctx context.Context, root *os.Root, name string) error {
	info, err := root.Stat(name)
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return errors.New("not a regular file")
	case info.Size() == 0:
		return errors.New("file is empty")
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".musicxml", ".xml", ".json", ".csv":
	default:
		return nil
	}
	const max = 32 << 20
	if info.Size() > max {
		return errors.New("file exceeds the 32 MiB automatic format-check limit")
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return err
	}
	if len(data) > max {
		return errors.New("file exceeds the 32 MiB automatic format-check limit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch ext {
	case ".xml", ".musicxml":
		d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
		depth, roots := 0, 0
		for ctx.Err() == nil {
			t, err := d.Token()
			if err == io.EOF && roots == 1 && depth == 0 {
				return nil
			}
			if err != nil {
				return fmt.Errorf("invalid XML at byte %d", d.InputOffset())
			}
			switch t := t.(type) {
			case xml.StartElement:
				if depth == 0 {
					roots++
					if roots != 1 {
						return errors.New("multiple XML roots")
					}
					if ext == ".musicxml" && t.Name.Local != "score-partwise" && t.Name.Local != "score-timewise" {
						return errors.New("expected a MusicXML score root")
					}
				}
				depth++
			case xml.EndElement:
				depth--
			case xml.CharData:
				if depth == 0 && len(bytes.TrimSpace(t)) != 0 {
					return errors.New("text outside the XML root")
				}
			}
		}
	case ".json":
		if !json.Valid(data) {
			return errors.New("invalid JSON")
		}
	case ".csv":
		r := csv.NewReader(bytes.NewReader(data))
		r.ReuseRecord = true
		r.FieldsPerRecord = -1
		for rows := 0; ctx.Err() == nil; rows++ {
			_, err := r.Read()
			if err == io.EOF && rows > 0 {
				return nil
			}
			if err != nil {
				return fmt.Errorf("invalid CSV at record %d", rows+1)
			}
		}
	}
	return ctx.Err()
}
