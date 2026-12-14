package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	replaceOutput     = regexp.MustCompile(`(?i)改为|改成|改用|换成|改名为|\b(?:rename|change|replace)\b.*?\b(?:to|with)\s+`)
	outputTarget      = regexp.MustCompile(`(?i)^(?:请)?(?:(?:把|将)?(?:输出(?:路径|文件)?|文件名|交付文件|目标文件))?\s*(?:改|换)|^(?:change|rename|replace) (?:the )?(?:output(?: file| path)?|filename) (?:to|with)$`)
	cancelOutput      = regexp.MustCompile(`(?i)^(?:请)?(?:(?:取消|不用|无需|不要|不再)(?:生成|创建|写入|输出|交付|保存|写|导出)?|(?:cancel|skip|do not (?:write|create|save|generate))\b)\s*`)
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

func outputPathsInClause(clause string) []string {
	var paths []string
	verb := outputVerb.FindStringSubmatchIndex(clause)
	if verb == nil {
		return nil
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
	return paths
}

func requestedOutputPaths(text string) []string {
	var paths []string
	for _, output := range deliveryOutputs([]string{text}) {
		paths = append(paths, output.Output)
	}
	return paths
}

// Apply explicit path changes in order. A formatting correction leaves the
// original file checks in force. Quoted examples never change the scope.
func deliveryOutputs(inputs []string) []deliveryItem {
	var outputs []deliveryItem
	for i, input := range inputs {
		for _, line := range requestLines(input) {
			for _, clause := range outputClause.Split(strings.TrimLeft(line, "- *\t"), -1) {
				clause = strings.TrimSpace(clause)
				if i > 0 && len(outputs) > 0 {
					outputs, clause = amendOutputs(outputs, clause)
				}
				for _, path := range outputPathsInClause(clause) {
					if !slices.ContainsFunc(outputs, func(o deliveryItem) bool { return o.Output == path }) {
						outputs = append(outputs, deliveryItem{Text: "Output: " + path, Output: path, Input: i + 1})
					}
				}
			}
		}
	}
	return outputs
}

func amendOutputs(outputs []deliveryItem, clause string) ([]deliveryItem, string) {
	if prefix := cancelOutput.FindString(clause); prefix != "" {
		rest := strings.TrimSpace(clause[len(prefix):])
		if rest == "文件" || rest == "文件交付" || rest == "输出文件" {
			return nil, ""
		}
		cancelled := outputPathsInClause("Output: " + rest)
		return slices.DeleteFunc(outputs, func(o deliveryItem) bool { return slices.Contains(cancelled, o.Output) }), ""
	}
	if len(outputs) == 1 && strings.HasSuffix(strings.ToLower(clause), " instead") && len(outputPathsInClause(clause)) > 0 {
		return nil, clause
	}
	change := replaceOutput.FindStringIndex(clause)
	if change == nil {
		return outputs, clause
	}
	before := clause[:change[1]]
	next := strings.TrimSpace(clause[change[1]:])
	if len(outputPathsInClause(next)) == 0 {
		next = "Output: " + next
	}
	if len(outputPathsInClause(next)) == 0 {
		return outputs, clause
	}
	named := outputPath.FindAllString(before, -1)
	if len(outputs) == 1 && len(named) == 0 && outputTarget.MatchString(strings.TrimSpace(before)) {
		return nil, next
	}
	original := len(outputs)
	for _, path := range named {
		path = strings.Trim(path, "`\"'")
		outputs = slices.DeleteFunc(outputs, func(o deliveryItem) bool { return o.Output == path })
	}
	if len(outputs) == original {
		// A renamed input file is not an additional deliverable.
		return outputs, ""
	}
	return outputs, next
}

func (a *Agent) checkRequestedOutputFiles(ctx context.Context) error {
	state := turnRun(ctx)
	if state == nil || state.outcome.TaskRelation == turn.SideQuestion || a.workspaceRoot == "" {
		return nil
	}
	var paths []string
	for _, item := range deliveryOutputs(state.deliveryInputs()) {
		paths = append(paths, item.Output)
	}
	return checkOutputFiles(ctx, a.workspaceRoot, paths)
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
	var unverified error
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
			detail := fmt.Errorf("%s: %w", path, err)
			if !errors.Is(err, errOutputCheckLimit) {
				return detail
			}
			// A size limit on one file must not mask a later missing file.
			unverified = errors.Join(unverified, detail)
		}
	}
	return unverified
}

var errOutputCheckLimit = errors.New("file exceeds the 32 MiB automatic format-check limit")

type invalidOutput struct {
	cause  error
	digest [32]byte
}

func (e *invalidOutput) Error() string { return e.cause.Error() }
func (e *invalidOutput) Unwrap() error { return e.cause }

func (s *runState) noteFileFailure(err error) {
	key := err.Error()
	var invalid *invalidOutput
	if errors.As(err, &invalid) {
		key += string(invalid.digest[:])
	}
	if s.fileFailureKey != key {
		s.fileFailures = 0
	}
	s.fileFailureKey = key
	s.fileFailures++
}

func checkOutputFile(ctx context.Context, root *os.Root, name string) (result error) {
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
		return errOutputCheckLimit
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
		return errOutputCheckLimit
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = &invalidOutput{cause: result, digest: sha256.Sum256(data)}
		}
	}()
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
