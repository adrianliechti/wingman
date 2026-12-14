package hardtest

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// WorkspaceRoot is the directory the client-side tool simulators present to
// the model. Absolute paths below it and relative paths are both accepted.
const WorkspaceRoot = "/workspace"

// Workspace is an in-memory project. The editor, patch and shell simulators
// read and change it, so a scenario can check the final files instead of
// trusting what the model says it did. Nothing touches the real filesystem.
type Workspace struct {
	files map[string]string
	cwd   string
	env   map[string]string
}

func NewWorkspace(files map[string]string) *Workspace {
	return &Workspace{files: maps.Clone(files), env: map[string]string{"HOME": WorkspaceRoot}}
}

func (w *Workspace) File(name string) (string, bool) {
	rel, ok := w.resolve(name)
	if !ok {
		return "", false
	}
	content, ok := w.files[rel]
	return content, ok
}

func (w *Workspace) Paths() []string {
	return slices.Sorted(maps.Keys(w.files))
}

// resolve maps a model-supplied path to a clean path relative to the root.
func (w *Workspace) resolve(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "~" || strings.HasPrefix(name, "~/") {
		name = WorkspaceRoot + name[1:]
	}
	if !strings.HasPrefix(name, "/") {
		name = path.Join(WorkspaceRoot, w.cwd, name)
	}
	name = path.Clean(name)
	if name == WorkspaceRoot {
		return "", true
	}
	return strings.CutPrefix(name, WorkspaceRoot+"/")
}

func (w *Workspace) isDir(rel string) bool {
	if rel == "" {
		return true
	}
	for name := range w.files {
		if strings.HasPrefix(name, rel+"/") {
			return true
		}
	}
	return false
}

func display(rel string) string {
	return path.Join(WorkspaceRoot, rel)
}

// children lists the direct entries of a directory, directories with a
// trailing slash.
func (w *Workspace) children(dir string) []string {
	seen := map[string]bool{}
	prefix := dir + "/"
	if dir == "" {
		prefix = ""
	}
	for name := range w.files {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		if first, _, nested := strings.Cut(rest, "/"); nested {
			seen[first+"/"] = true
		} else {
			seen[rest] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (w *Workspace) below(dir string) []string {
	var names []string
	for _, name := range w.Paths() {
		if dir == "" || strings.HasPrefix(name, dir+"/") {
			names = append(names, name)
		}
	}
	return names
}

func splitLines(content string) []string {
	if content == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(content, "\n"), "\n")
}

func numbered(lines []string, first int) string {
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%6d\t%s\n", first+i, line)
	}
	return b.String()
}

// Edit runs one str_replace_based_edit_tool command (text_editor_20250728)
// and returns its output and whether it is an error result. Unlike the
// reference implementation it never expands tabs, so whitespace must survive
// every translation exactly.
func (w *Workspace) Edit(input map[string]any) (string, bool) {
	command, _ := input["command"].(string)
	name, _ := input["path"].(string)
	rel, ok := w.resolve(name)
	if name == "" || !ok {
		return fmt.Sprintf("The path %q is not an absolute path inside %s.", name, WorkspaceRoot), true
	}
	content, exists := w.files[rel]

	switch command {
	case "view":
		if !exists && w.isDir(rel) {
			var b strings.Builder
			fmt.Fprintf(&b, "Here are the files and directories up to 2 levels deep in %s, excluding hidden items:\n%s\n", display(rel), display(rel))
			for _, file := range w.below(rel) {
				if strings.Count(strings.TrimPrefix(file, rel+"/"), "/") < 2 {
					b.WriteString(display(file) + "\n")
				}
			}
			return b.String(), false
		}
		if !exists {
			return fmt.Sprintf("The path %s does not exist. Please provide a valid path.", display(rel)), true
		}
		lines := splitLines(content)
		first, last := 1, len(lines)
		if r, ok := input["view_range"].([]any); ok && len(r) == 2 {
			start, okStart := asInt(r[0])
			end, okEnd := asInt(r[1])
			if !okStart || !okEnd || start < 1 || start > len(lines) || end != -1 && (end < start || end > len(lines)) {
				return fmt.Sprintf("Invalid view_range %v for a file with %d lines.", r, len(lines)), true
			}
			first = start
			if end != -1 {
				last = end
			}
		}
		return fmt.Sprintf("Here's the result of running `cat -n` on %s:\n%s", display(rel), numbered(lines[first-1:last], first)), false

	case "create":
		text, ok := input["file_text"].(string)
		if !ok {
			return "Parameter `file_text` is required for command: create", true
		}
		if exists || w.isDir(rel) {
			return fmt.Sprintf("File already exists at: %s. Cannot overwrite files using command `create`.", display(rel)), true
		}
		w.files[rel] = text
		return "File created successfully at: " + display(rel), false

	case "str_replace":
		if !exists {
			return fmt.Sprintf("The path %s does not exist. Please provide a valid path.", display(rel)), true
		}
		old, ok := input["old_str"].(string)
		if !ok || old == "" {
			return "Parameter `old_str` is required for command: str_replace", true
		}
		replacement, _ := input["new_str"].(string)
		switch count := strings.Count(content, old); count {
		case 0:
			return fmt.Sprintf("No replacement was performed, old_str `%s` did not appear verbatim in %s.", old, display(rel)), true
		case 1:
		default:
			var lines []int
			offset := 0
			for range count {
				at := strings.Index(content[offset:], old) + offset
				lines = append(lines, strings.Count(content[:at], "\n")+1)
				offset = at + len(old)
			}
			return fmt.Sprintf("No replacement was performed. Multiple occurrences of old_str `%s` in lines %v. Please ensure it is unique", old, lines), true
		}
		at := strings.Index(content, old)
		w.files[rel] = content[:at] + replacement + content[at+len(old):]
		line := strings.Count(content[:at], "\n") + 1
		lines := splitLines(w.files[rel])
		end := min(len(lines), line+strings.Count(replacement, "\n")+4)
		start := max(1, line-4)
		return fmt.Sprintf("The file %s has been edited. Here's the result of running `cat -n` on a snippet of %s:\n%sReview the changes and make sure they are as expected. Edit the file again if necessary.", display(rel), display(rel), numbered(lines[start-1:end], start)), false

	case "insert":
		if !exists {
			return fmt.Sprintf("The path %s does not exist. Please provide a valid path.", display(rel)), true
		}
		text, ok := input["insert_text"].(string)
		if !ok {
			text, ok = input["new_str"].(string)
		}
		after, okLine := asInt(input["insert_line"])
		lines := splitLines(content)
		if !ok || !okLine || after < 0 || after > len(lines) {
			return fmt.Sprintf("Invalid `insert_line` parameter: %v. It should be within the range of lines of the file: [0, %d]", input["insert_line"], len(lines)), true
		}
		inserted := splitLines(text)
		if text != "" && len(inserted) == 0 {
			inserted = []string{""}
		}
		result := slices.Concat(lines[:after], inserted, lines[after:])
		w.files[rel] = strings.Join(result, "\n") + "\n"
		return fmt.Sprintf("The file %s has been edited. Here's the result of running `cat -n` on a snippet of the edited file:\n%sReview the changes and make sure they are as expected (correct indentation, no duplicate lines, etc). Edit the file again if necessary.", display(rel), numbered(inserted, after+1)), false
	}

	return fmt.Sprintf("Unrecognized command %q. The allowed commands are: view, create, str_replace, insert", command), true
}

func asInt(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), v == float64(int(v))
	case int:
		return v, true
	}
	return 0, false
}

// ApplyOperation applies one Responses apply_patch operation: create_file
// with "+"-prefixed lines, update_file with a V4A diff, or delete_file.
func (w *Workspace) ApplyOperation(op map[string]any) (string, error) {
	kind, _ := op["type"].(string)
	name, _ := op["path"].(string)
	diff, _ := op["diff"].(string)
	rel, ok := w.resolve(name)
	if name == "" || !ok || rel == "" {
		return "", fmt.Errorf("invalid path %q", name)
	}
	files := maps.Clone(w.files)
	if err := applyFile(files, kind, rel, "", diff); err != nil {
		return "", err
	}
	w.files = files
	return fmt.Sprintf("%s %s", strings.TrimSuffix(kind, "_file"), display(rel)), nil
}

// ApplyEnvelope applies a freeform "*** Begin Patch" envelope atomically:
// either every file operation succeeds or the workspace is unchanged.
func (w *Workspace) ApplyEnvelope(patch string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(patch), "\r\n", "\n"), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "*** Begin Patch" || strings.TrimSpace(lines[len(lines)-1]) != "*** End Patch" {
		return "", errors.New("the patch must start with *** Begin Patch and end with *** End Patch")
	}

	type section struct {
		kind, path, move string
		body             []string
	}
	var sections []*section
	for _, line := range lines[1 : len(lines)-1] {
		header := func(prefix, kind string) bool {
			name, ok := strings.CutPrefix(line, prefix)
			if ok {
				sections = append(sections, &section{kind: kind, path: strings.TrimSpace(name)})
			}
			return ok
		}
		if header("*** Add File: ", "create_file") || header("*** Update File: ", "update_file") || header("*** Delete File: ", "delete_file") {
			continue
		}
		if len(sections) == 0 {
			return "", fmt.Errorf("unexpected line before the first file header: %q", line)
		}
		current := sections[len(sections)-1]
		if move, ok := strings.CutPrefix(line, "*** Move to: "); ok && current.kind == "update_file" {
			current.move = strings.TrimSpace(move)
			continue
		}
		current.body = append(current.body, line)
	}
	if len(sections) == 0 {
		return "", errors.New("the patch contains no file operations")
	}

	files := maps.Clone(w.files)
	var summary []string
	for _, s := range sections {
		rel, ok := w.resolve(s.path)
		if !ok || rel == "" {
			return "", fmt.Errorf("invalid path %q", s.path)
		}
		move := ""
		if s.move != "" {
			if move, ok = w.resolve(s.move); !ok || move == "" {
				return "", fmt.Errorf("invalid move destination %q", s.move)
			}
		}
		diff := strings.Join(s.body, "\n")
		if len(s.body) > 0 {
			diff += "\n"
		}
		if err := applyFile(files, s.kind, rel, move, diff); err != nil {
			return "", err
		}
		entry := strings.TrimSuffix(s.kind, "_file") + " " + display(rel)
		if move != "" {
			entry += " -> " + display(move)
		}
		summary = append(summary, entry)
	}
	w.files = files
	return "Success. Updated the following files:\n" + strings.Join(summary, "\n"), nil
}

func applyFile(files map[string]string, kind, rel, move, diff string) error {
	content, exists := files[rel]
	switch kind {
	case "create_file":
		if exists {
			return fmt.Errorf("file already exists: %s", display(rel))
		}
		var b strings.Builder
		for _, line := range splitLines(diff) {
			b.WriteString(strings.TrimPrefix(line, "+") + "\n")
		}
		files[rel] = b.String()
	case "delete_file":
		if !exists {
			return fmt.Errorf("file not found: %s", display(rel))
		}
		delete(files, rel)
	case "update_file":
		if !exists {
			return fmt.Errorf("file not found: %s", display(rel))
		}
		updated := content
		if strings.TrimSpace(diff) != "" {
			var err error
			if updated, err = applyDiff(content, diff); err != nil {
				return fmt.Errorf("%s: %w", display(rel), err)
			}
		}
		if move != "" {
			if _, taken := files[move]; taken {
				return fmt.Errorf("move destination already exists: %s", display(move))
			}
			delete(files, rel)
			rel = move
		}
		files[rel] = updated
	default:
		return fmt.Errorf("unknown operation %q", kind)
	}
	return nil
}

type hunk struct {
	anchor   string
	old, new []string
}

// applyDiff applies V4A hunks in order. Each hunk's context and removed lines
// must occur after the previous hunk. Matching tries exact lines first, then
// ignores trailing and finally surrounding whitespace, as the reference
// applier does.
func applyDiff(content, diff string) (string, error) {
	var hunks []*hunk
	current := func() *hunk {
		if len(hunks) == 0 {
			hunks = append(hunks, &hunk{})
		}
		return hunks[len(hunks)-1]
	}
	for _, line := range splitLines(diff) {
		switch {
		case strings.HasPrefix(line, "@@"):
			anchor := strings.TrimSpace(strings.TrimPrefix(line, "@@"))
			if strings.HasPrefix(anchor, "-") {
				anchor = ""
			}
			hunks = append(hunks, &hunk{anchor: anchor})
		case line == "*** End of File", strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "), strings.HasPrefix(line, `\ `):
		case strings.HasPrefix(line, "+"):
			h := current()
			h.new = append(h.new, line[1:])
		case strings.HasPrefix(line, "-"):
			h := current()
			h.old = append(h.old, line[1:])
		default:
			h := current()
			text := strings.TrimPrefix(line, " ")
			h.old = append(h.old, text)
			h.new = append(h.new, text)
		}
	}

	lines := splitLines(content)
	cursor := 0
	for _, h := range hunks {
		start := cursor
		if h.anchor != "" {
			found := false
			for i := cursor; i < len(lines); i++ {
				if strings.Contains(lines[i], h.anchor) || strings.TrimSpace(lines[i]) == strings.TrimSpace(h.anchor) {
					start, found = i, true
					break
				}
			}
			if !found && len(h.old) == 0 {
				return "", fmt.Errorf("context %q not found", h.anchor)
			}
			if len(h.old) == 0 {
				start++
			}
		}
		at := len(lines)
		if len(h.old) > 0 {
			at = find(lines, h.old, start)
			if at < 0 && start != cursor {
				at = find(lines, h.old, cursor)
			}
			if at < 0 {
				return "", fmt.Errorf("hunk does not apply; expected lines not found:\n%s", strings.Join(h.old, "\n"))
			}
		} else if h.anchor != "" {
			at = start
		}
		lines = slices.Concat(lines[:at], h.new, lines[at+len(h.old):])
		cursor = at + len(h.new)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func find(lines, want []string, from int) int {
	for _, normalize := range []func(string) string{
		func(s string) string { return s },
		func(s string) string { return strings.TrimRight(s, " \t") },
		strings.TrimSpace,
	} {
	search:
		for i := from; i+len(want) <= len(lines); i++ {
			for j, line := range want {
				if normalize(lines[i+j]) != normalize(line) {
					continue search
				}
			}
			return i
		}
	}
	return -1
}
