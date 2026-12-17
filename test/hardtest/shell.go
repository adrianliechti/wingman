package hardtest

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ShellResult is the outcome of one simulated command line.
type ShellResult struct {
	Stdout, Stderr string
	ExitCode       int
}

// Output joins stdout and stderr the way a terminal shows them.
func (r ShellResult) Output() string {
	return r.Stdout + r.Stderr
}

// Run interprets a command line against the workspace: sequences (; && ||),
// pipes, quoting, $VAR expansion and redirections, with the read-only
// commands the scenarios need plus cd and export. The workspace is read-only
// to the shell so that every edit goes through the editing tool under test.
// Unknown programs fail like missing binaries. Nothing is executed.
func (w *Workspace) Run(line string) ShellResult {
	segments, err := sequence(line)
	if err != nil {
		return ShellResult{Stderr: "bash: " + err.Error() + "\n", ExitCode: 2}
	}

	var result ShellResult
	status := 0
	for _, segment := range segments {
		if segment.connector == "&&" && status != 0 || segment.connector == "||" && status == 0 {
			continue
		}
		// Expand variables only now, after earlier commands ran.
		tokens, err := w.tokenize(segment.text)
		if err != nil {
			return ShellResult{Stdout: result.Stdout, Stderr: result.Stderr + "bash: " + err.Error() + "\n", ExitCode: 2}
		}
		if len(tokens) == 0 {
			continue
		}
		var pipeline [][]token
		var command []token
		for _, tok := range tokens {
			if tok.op && tok.text == "|" {
				pipeline = append(pipeline, command)
				command = nil
				continue
			}
			command = append(command, tok)
		}
		out := w.pipeline(append(pipeline, command))
		result.Stdout += out.Stdout
		result.Stderr += out.Stderr
		status = out.ExitCode
	}

	result.ExitCode = status
	return result
}

type segment struct {
	text, connector string
}

// sequence splits a command line at unquoted ;, &&, ||, & and newlines.
func sequence(line string) ([]segment, error) {
	var segments []segment
	var b strings.Builder
	connector := ""
	cut := func(next string) {
		if text := strings.TrimSpace(b.String()); text != "" {
			segments = append(segments, segment{text, connector})
		}
		b.Reset()
		connector = next
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\'' || c == '"':
			end := i + 1
			for end < len(line) && line[end] != c {
				if c == '"' && line[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(line) {
				return nil, fmt.Errorf("unexpected EOF while looking for matching `%c'", c)
			}
			b.WriteString(line[i : end+1])
			i = end
		case c == '\\' && i+1 < len(line):
			b.WriteString(line[i : i+2])
			i++
		case c == '#' && (i == 0 || strings.ContainsRune(" \t\n;&|", rune(line[i-1]))):
			for i+1 < len(line) && line[i+1] != '\n' {
				i++
			}
		case c == '\n' || c == ';':
			cut(";")
		case c == '&' && strings.HasPrefix(line[i:], "&&"):
			cut("&&")
			i++
		case c == '|' && strings.HasPrefix(line[i:], "||"):
			cut("||")
			i++
		case c == '&' && !strings.HasPrefix(line[i:], "&>") && (i == 0 || line[i-1] != '>'):
			cut(";")
		default:
			b.WriteByte(c)
		}
	}
	cut("")
	return segments, nil
}

// Exec runs an argv as a local_shell action. A "bash -lc script" style
// invocation runs its script through Run.
func (w *Workspace) Exec(argv []string, workdir string, env map[string]string) ShellResult {
	if len(argv) == 0 {
		return ShellResult{Stderr: "empty command\n", ExitCode: 2}
	}
	saved := w.cwd
	defer func() { w.cwd = saved }()
	if workdir != "" {
		rel, ok := w.resolve(workdir)
		if !ok || !w.isDir(rel) {
			return ShellResult{Stderr: fmt.Sprintf("working directory %s does not exist\n", workdir), ExitCode: 1}
		}
		w.cwd = rel
	}
	for key, value := range env {
		w.env[key] = value
	}
	if script, ok := shellScript(argv); ok {
		return w.Run(script)
	}
	var b strings.Builder
	for i, arg := range argv {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("'" + strings.ReplaceAll(arg, "'", `'\''`) + "'")
	}
	return w.Run(b.String())
}

func shellScript(argv []string) (string, bool) {
	if len(argv) < 3 || !slices.Contains([]string{"bash", "sh", "zsh", "/bin/bash", "/bin/sh", "/bin/zsh"}, argv[0]) {
		return "", false
	}
	for i := 1; i < len(argv)-1; i++ {
		if flag := argv[i]; strings.HasPrefix(flag, "-") && strings.Contains(flag, "c") {
			return argv[len(argv)-1], true
		}
	}
	return "", false
}

type token struct {
	text string
	op   bool
}

func (w *Workspace) tokenize(line string) ([]token, error) {
	var tokens []token
	var word strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			tokens = append(tokens, token{text: word.String()})
		}
		word.Reset()
		inWord = false
	}
	op := func(text string) {
		flush()
		tokens = append(tokens, token{text: text, op: true})
	}
	expand := func(s string, i int) (string, int) {
		name := ""
		j := i + 1
		if j < len(s) && s[j] == '{' {
			end := strings.IndexByte(s[j:], '}')
			if end < 0 {
				return "$", i + 1
			}
			name, j = s[j+1:j+end], j+end+1
		} else {
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			name = s[i+1 : j]
		}
		if name == "" {
			return "$", i + 1
		}
		if name == "PWD" {
			return display(w.cwd), j
		}
		return w.env[name], j
	}

	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == ' ' || c == '\t':
			flush()
			i++
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("unexpected EOF while looking for matching `''")
			}
			word.WriteString(line[i+1 : i+1+end])
			inWord = true
			i += end + 2
		case c == '"':
			i++
			for {
				if i >= len(line) {
					return nil, fmt.Errorf("unexpected EOF while looking for matching `\"'")
				}
				if line[i] == '"' {
					i++
					break
				}
				if line[i] == '\\' && i+1 < len(line) && strings.ContainsRune("\"\\$`", rune(line[i+1])) {
					word.WriteByte(line[i+1])
					i += 2
					continue
				}
				if line[i] == '$' {
					value, next := expand(line, i)
					word.WriteString(value)
					i = next
					continue
				}
				word.WriteByte(line[i])
				i++
			}
			inWord = true
		case c == '\\' && i+1 < len(line):
			if line[i+1] != '\n' {
				word.WriteByte(line[i+1])
				inWord = true
			}
			i += 2
		case c == '$':
			value, next := expand(line, i)
			word.WriteString(value)
			inWord = true
			i = next
		case c == '&' && strings.HasPrefix(line[i:], "&>"):
			op("2>&1")
			tokens = append(tokens, token{text: ">", op: true})
			i += 2
		case c == '|':
			op("|")
			i++
		case c == '>' || c == '<':
			prefix := ""
			if inWord && (word.String() == "2" || word.String() == "1") {
				prefix = word.String()
				word.Reset()
				inWord = false
			}
			flush()
			switch {
			case strings.HasPrefix(line[i:], ">&1") || strings.HasPrefix(line[i:], ">&2"):
				tokens = append(tokens, token{text: prefix + line[i:i+3], op: true})
				i += 3
			case strings.HasPrefix(line[i:], ">>"):
				tokens = append(tokens, token{text: prefix + ">>", op: true})
				i += 2
			default:
				tokens = append(tokens, token{text: prefix + string(c), op: true})
				i++
			}
		default:
			word.WriteByte(c)
			inWord = true
			i++
		}
	}
	flush()
	return tokens, nil
}

func (w *Workspace) pipeline(commands [][]token) ShellResult {
	var result ShellResult
	stdin := ""
	for _, command := range commands {
		var argv []string
		stdout, stderr, mergeErr, dropErr := "", "", false, false
		var target string
		for i := 0; i < len(command); i++ {
			tok := command[i]
			if !tok.op {
				argv = append(argv, tok.text)
				continue
			}
			switch tok.text {
			case "2>&1":
				mergeErr = true
			case ">&2", "1>&2":
			case "<", ">", ">>", "1>", "1>>", "2>", "2>>":
				if i+1 >= len(command) || command[i+1].op {
					return ShellResult{Stderr: "bash: syntax error near unexpected token `newline'\n", ExitCode: 2}
				}
				file := command[i+1].text
				i++
				switch {
				case tok.text == "<":
					content, ok := w.File(file)
					if !ok {
						return ShellResult{Stderr: fmt.Sprintf("bash: %s: No such file or directory\n", file), ExitCode: 1}
					}
					stdin = content
				case strings.HasPrefix(tok.text, "2"):
					dropErr = dropErr || file == "/dev/null"
				case file != "/dev/null":
					target = file
				default:
					target = "/dev/null"
				}
			}
		}
		out := w.command(argv, stdin)
		stdout, stderr = out.Stdout, out.Stderr
		if dropErr {
			stderr = ""
		}
		if mergeErr {
			stdout, stderr = stdout+stderr, ""
		}
		if target != "" && target != "/dev/null" {
			return ShellResult{Stdout: result.Stdout, Stderr: result.Stderr + fmt.Sprintf("bash: %s: Read-only file system\n", target), ExitCode: 1}
		}
		if target == "/dev/null" {
			stdout = ""
		}
		result.Stderr += stderr
		result.ExitCode = out.ExitCode
		stdin = stdout
	}
	result.Stdout = stdin
	return result
}

func fail(code int, format string, args ...any) ShellResult {
	return ShellResult{Stderr: fmt.Sprintf(format, args...) + "\n", ExitCode: code}
}

// flags separates single-letter flags from operands; "-n 5" style values are
// taken for the listed letters.
func flags(args []string, valued string) (map[string]string, []string) {
	set := map[string]string{}
	var operands []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			operands = append(operands, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' || operands != nil && !strings.HasPrefix(arg, "-") {
			operands = append(operands, arg)
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, value, _ := strings.Cut(arg[2:], "=")
			set[name] = value
			continue
		}
		if _, err := strconv.Atoi(arg[1:]); err == nil {
			set["n"] = arg[1:]
			continue
		}
		for j := 1; j < len(arg); j++ {
			letter := string(arg[j])
			if strings.Contains(valued, letter) {
				value := arg[j+1:]
				if value == "" && i+1 < len(args) {
					value = args[i+1]
					i++
				}
				set[letter] = value
				break
			}
			set[letter] = ""
		}
	}
	return set, operands
}

func has(set map[string]string, names ...string) bool {
	for _, name := range names {
		if _, ok := set[name]; ok {
			return true
		}
	}
	return false
}

// inputs returns the named files, or stdin when there are none.
func (w *Workspace) inputs(program string, operands []string, stdin string) ([][2]string, ShellResult, bool) {
	if len(operands) == 0 {
		return [][2]string{{"", stdin}}, ShellResult{}, true
	}
	var files [][2]string
	for _, name := range operands {
		if name == "-" {
			files = append(files, [2]string{"", stdin})
			continue
		}
		rel, ok := w.resolve(name)
		if ok && w.isDir(rel) {
			if _, file := w.files[rel]; !file {
				return nil, fail(1, "%s: %s: Is a directory", program, name), false
			}
		}
		content, exists := w.files[rel]
		if !ok || !exists {
			return nil, fail(1, "%s: %s: No such file or directory", program, name), false
		}
		files = append(files, [2]string{name, content})
	}
	return files, ShellResult{}, true
}

func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func (w *Workspace) command(argv []string, stdin string) ShellResult {
	if len(argv) == 0 {
		return ShellResult{Stdout: stdin}
	}
	for len(argv) > 0 && strings.Contains(argv[0], "=") && !strings.HasPrefix(argv[0], "=") {
		key, value, _ := strings.Cut(argv[0], "=")
		w.env[key] = value
		argv = argv[1:]
	}
	if len(argv) == 0 {
		return ShellResult{}
	}
	program, args := path.Base(argv[0]), argv[1:]

	switch program {
	case "true", ":":
		return ShellResult{}
	case "false":
		return ShellResult{ExitCode: 1}

	case "bash", "sh", "zsh":
		if script, ok := shellScript(argv); ok {
			return w.Run(script)
		}
		return fail(2, "%s: interactive shells are not available", program)

	case "cd":
		target := WorkspaceRoot
		if len(args) > 0 {
			target = args[0]
		}
		rel, ok := w.resolve(target)
		if !ok || !w.isDir(rel) {
			return fail(1, "bash: cd: %s: No such file or directory", target)
		}
		w.cwd = rel
		return ShellResult{}

	case "pwd":
		return ShellResult{Stdout: display(w.cwd) + "\n"}

	case "export":
		for _, arg := range args {
			if key, value, ok := strings.Cut(arg, "="); ok {
				w.env[key] = value
			}
		}
		return ShellResult{}

	case "unset":
		for _, arg := range args {
			delete(w.env, arg)
		}
		return ShellResult{}

	case "env", "printenv":
		if len(args) > 0 {
			value, ok := w.env[args[0]]
			if !ok {
				return ShellResult{ExitCode: 1}
			}
			return ShellResult{Stdout: value + "\n"}
		}
		var lines []string
		for _, key := range slices.Sorted(func(yield func(string) bool) {
			for key := range w.env {
				if !yield(key) {
					return
				}
			}
		}) {
			lines = append(lines, key+"="+w.env[key])
		}
		return ShellResult{Stdout: joinLines(lines)}

	case "echo":
		newline := true
		escapes := false
		for len(args) > 0 && (args[0] == "-n" || args[0] == "-e" || args[0] == "-ne" || args[0] == "-en") {
			newline = newline && !strings.Contains(args[0], "n")
			escapes = escapes || strings.Contains(args[0], "e")
			args = args[1:]
		}
		text := strings.Join(args, " ")
		if escapes {
			text = unescape(text)
		}
		if newline {
			text += "\n"
		}
		return ShellResult{Stdout: text}

	case "printf":
		if len(args) == 0 {
			return fail(2, "printf: usage: printf format [arguments]")
		}
		format, values := unescape(args[0]), args[1:]
		var b strings.Builder
		for {
			used := 0
			for i := 0; i < len(format); i++ {
				if format[i] != '%' || i+1 >= len(format) {
					b.WriteByte(format[i])
					continue
				}
				i++
				switch format[i] {
				case '%':
					b.WriteByte('%')
				case 's', 'd':
					if used < len(values) {
						b.WriteString(values[used])
					}
					used++
				default:
					b.WriteByte('%')
					b.WriteByte(format[i])
				}
			}
			values = values[min(used, len(values)):]
			if used == 0 || len(values) == 0 {
				break
			}
		}
		return ShellResult{Stdout: b.String()}

	case "cat", "nl":
		set, operands := flags(args, "")
		files, failure, ok := w.inputs(program, operands, stdin)
		if !ok {
			return failure
		}
		var b strings.Builder
		n := 0
		for _, f := range files {
			if program == "cat" && !has(set, "n") {
				b.WriteString(f[1])
				continue
			}
			for _, line := range splitLines(f[1]) {
				n++
				fmt.Fprintf(&b, "%6d\t%s\n", n, line)
			}
		}
		return ShellResult{Stdout: b.String()}

	case "head", "tail":
		set, operands := flags(args, "nc")
		count := 10
		if value, ok := set["n"]; ok {
			n, err := strconv.Atoi(strings.TrimPrefix(value, "+"))
			if err != nil {
				return fail(1, "%s: invalid number of lines: %q", program, value)
			}
			count = n
		}
		files, failure, ok := w.inputs(program, operands, stdin)
		if !ok {
			return failure
		}
		var b strings.Builder
		for i, f := range files {
			if len(files) > 1 {
				if i > 0 {
					b.WriteString("\n")
				}
				fmt.Fprintf(&b, "==> %s <==\n", f[0])
			}
			lines := splitLines(f[1])
			if program == "head" {
				lines = lines[:min(count, len(lines))]
			} else {
				lines = lines[max(0, len(lines)-count):]
			}
			b.WriteString(joinLines(lines))
		}
		return ShellResult{Stdout: b.String()}

	case "wc":
		set, operands := flags(args, "")
		files, failure, ok := w.inputs(program, operands, stdin)
		if !ok {
			return failure
		}
		var b strings.Builder
		for _, f := range files {
			var counts []string
			if has(set, "l") || len(set) == 0 {
				counts = append(counts, strconv.Itoa(strings.Count(f[1], "\n")))
			}
			if has(set, "w") || len(set) == 0 {
				counts = append(counts, strconv.Itoa(len(strings.Fields(f[1]))))
			}
			if has(set, "c", "m") || len(set) == 0 {
				counts = append(counts, strconv.Itoa(len(f[1])))
			}
			line := strings.Join(counts, " ")
			if f[0] != "" {
				line += " " + f[0]
			}
			b.WriteString(line + "\n")
		}
		return ShellResult{Stdout: b.String()}

	case "grep", "egrep", "fgrep", "rg":
		return w.grep(program, args, stdin)

	case "sed":
		return w.sed(args, stdin)

	case "sort":
		set, operands := flags(args, "kt")
		files, failure, ok := w.inputs(program, operands, stdin)
		if !ok {
			return failure
		}
		var lines []string
		for _, f := range files {
			lines = append(lines, splitLines(f[1])...)
		}
		slices.Sort(lines)
		if has(set, "u") {
			lines = slices.Compact(lines)
		}
		if has(set, "r") {
			slices.Reverse(lines)
		}
		return ShellResult{Stdout: joinLines(lines)}

	case "uniq":
		set, operands := flags(args, "")
		files, failure, ok := w.inputs(program, operands, stdin)
		if !ok {
			return failure
		}
		lines := slices.Compact(splitLines(files[0][1]))
		if has(set, "c") {
			return fail(1, "uniq: -c is not supported here")
		}
		return ShellResult{Stdout: joinLines(lines)}

	case "ls":
		return w.ls(args)

	case "find":
		return w.find(args)

	case "test", "[":
		if program == "[" {
			if len(args) == 0 || args[len(args)-1] != "]" {
				return fail(2, "[: missing `]'")
			}
			args = args[:len(args)-1]
		}
		if len(args) != 2 {
			return ShellResult{ExitCode: 2}
		}
		rel, ok := w.resolve(args[1])
		_, file := w.files[rel]
		switch args[0] {
		case "-f":
			ok = ok && file
		case "-d":
			ok = ok && !file && w.isDir(rel)
		case "-e":
			ok = ok && (file || w.isDir(rel))
		default:
			return ShellResult{ExitCode: 2}
		}
		if ok {
			return ShellResult{}
		}
		return ShellResult{ExitCode: 1}

	case "which":
		var lines []string
		for _, arg := range args {
			lines = append(lines, "/usr/bin/"+arg)
		}
		return ShellResult{Stdout: joinLines(lines)}

	case "rm", "mv", "cp", "touch", "mkdir", "rmdir", "tee", "chmod", "ln", "truncate":
		return fail(1, "%s: cannot modify files: Read-only file system", program)
	}

	return fail(127, "bash: %s: command not found", argv[0])
}

func unescape(s string) string {
	return strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\\`, `\`).Replace(s)
}

func (w *Workspace) ls(args []string) ShellResult {
	set, operands := flags(args, "")
	if len(operands) == 0 {
		operands = []string{"."}
	}
	long := has(set, "l")
	var b strings.Builder
	status := 0
	for i, name := range operands {
		rel, ok := w.resolve(name)
		content, file := w.files[rel]
		if !ok || !file && !w.isDir(rel) {
			fmt.Fprintf(&b, "")
			status = 2
			return ShellResult{Stdout: b.String(), Stderr: fmt.Sprintf("ls: cannot access '%s': No such file or directory\n", name), ExitCode: status}
		}
		entry := func(display string, size int, dir bool) {
			if !long {
				b.WriteString(display + "\n")
				return
			}
			mode := "-rw-r--r--"
			if dir {
				mode, size = "drwxr-xr-x", 64
			}
			fmt.Fprintf(&b, "%s 1 dev dev %5d Dec 14 09:00 %s\n", mode, size, display)
		}
		if file {
			entry(name, len(content), false)
			continue
		}
		if len(operands) > 1 {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(name + ":\n")
		}
		if has(set, "R") {
			for _, f := range w.below(rel) {
				entry(strings.TrimPrefix(f, rel+"/"), len(w.files[f]), false)
			}
			continue
		}
		for _, child := range w.children(rel) {
			dir := strings.HasSuffix(child, "/")
			entry(strings.TrimSuffix(child, "/"), len(w.files[path.Join(rel, child)]), dir)
		}
	}
	return ShellResult{Stdout: b.String(), ExitCode: status}
}

func (w *Workspace) find(args []string) ShellResult {
	roots := []string{}
	pattern, kind, depth := "", "", -1
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-name", "-iname":
			if i+1 < len(args) {
				pattern = args[i+1]
				i++
			}
		case "-type":
			if i+1 < len(args) {
				kind = args[i+1]
				i++
			}
		case "-maxdepth":
			if i+1 < len(args) {
				depth, _ = strconv.Atoi(args[i+1])
				i++
			}
		default:
			if strings.HasPrefix(args[i], "-") {
				return fail(1, "find: unsupported predicate %s", args[i])
			}
			roots = append(roots, args[i])
		}
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	var lines []string
	for _, root := range roots {
		rel, ok := w.resolve(root)
		if !ok || !w.isDir(rel) {
			return fail(1, "find: '%s': No such file or directory", root)
		}
		dirs := map[string]bool{}
		for _, file := range w.below(rel) {
			rest := strings.TrimPrefix(file, rel+"/")
			if rel == "" {
				rest = file
			}
			parts := strings.Split(rest, "/")
			for i := 1; i < len(parts); i++ {
				dirs[strings.Join(parts[:i], "/")] = true
			}
			if depth >= 0 && len(parts) > depth {
				continue
			}
			if kind == "d" {
				continue
			}
			if matched, _ := path.Match(pattern, parts[len(parts)-1]); pattern == "" || matched {
				lines = append(lines, path.Join(root, rest))
			}
		}
		if kind != "f" {
			for dir := range dirs {
				parts := strings.Split(dir, "/")
				if depth >= 0 && len(parts) > depth {
					continue
				}
				if matched, _ := path.Match(pattern, parts[len(parts)-1]); pattern == "" || matched {
					lines = append(lines, path.Join(root, dir))
				}
			}
			if pattern == "" && depth != 0 {
				lines = append(lines, root)
			}
		}
	}
	slices.Sort(lines)
	return ShellResult{Stdout: joinLines(lines)}
}

func (w *Workspace) grep(program string, args []string, stdin string) ShellResult {
	set, operands := flags(args, "eABCm")
	pattern := ""
	if value, ok := set["e"]; ok {
		pattern = value
	} else if len(operands) > 0 {
		pattern, operands = operands[0], operands[1:]
	} else {
		return fail(2, "usage: %s pattern [file ...]", program)
	}
	recursive := program == "rg" || has(set, "r", "R")
	if recursive && len(operands) == 0 {
		operands = []string{"."}
	}
	if program == "fgrep" || has(set, "F", "fixed-strings") {
		pattern = regexp.QuoteMeta(pattern)
	} else if program == "grep" && !has(set, "E") {
		pattern = strings.NewReplacer(`\|`, "|", `\(`, "(", `\)`, ")", `\+`, "+", `\?`, "?").Replace(pattern)
	}
	if has(set, "w") {
		pattern = `\b(?:` + pattern + `)\b`
	}
	if has(set, "i") || program == "rg" && has(set, "i") {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fail(2, "%s: invalid regular expression: %v", program, err)
	}

	var files [][2]string
	if recursive {
		for _, name := range operands {
			rel, ok := w.resolve(name)
			if content, file := w.files[rel]; ok && file {
				files = append(files, [2]string{name, content})
				continue
			}
			if !ok || !w.isDir(rel) {
				return fail(2, "%s: %s: No such file or directory", program, name)
			}
			for _, f := range w.below(rel) {
				shown := path.Join(name, strings.TrimPrefix(f, rel+"/"))
				if rel == "" {
					shown = path.Join(name, f)
				}
				files = append(files, [2]string{shown, w.files[f]})
			}
		}
	} else {
		var failure ShellResult
		var ok bool
		if files, failure, ok = w.inputs(program, operands, stdin); !ok {
			failure.ExitCode = 2
			return failure
		}
	}

	prefix := len(files) > 1 || recursive || has(set, "H")
	if has(set, "h") {
		prefix = false
	}
	numbers := has(set, "n") || program == "rg" && !has(set, "N")
	invert := has(set, "v")
	var b strings.Builder
	matched := false
	for _, f := range files {
		count := 0
		for i, line := range splitLines(f[1]) {
			if re.MatchString(line) == invert {
				continue
			}
			count++
			matched = true
			if has(set, "c", "l", "q") {
				continue
			}
			if prefix && f[0] != "" {
				b.WriteString(f[0] + ":")
			}
			if numbers {
				fmt.Fprintf(&b, "%d:", i+1)
			}
			if has(set, "o") {
				b.WriteString(strings.Join(re.FindAllString(line, -1), "\n"+f[0]+":") + "\n")
				continue
			}
			b.WriteString(line + "\n")
		}
		switch {
		case has(set, "q"):
		case has(set, "l"):
			if count > 0 {
				b.WriteString(f[0] + "\n")
			}
		case has(set, "c"):
			if prefix && f[0] != "" {
				b.WriteString(f[0] + ":")
			}
			fmt.Fprintf(&b, "%d\n", count)
		}
	}
	if !matched {
		return ShellResult{Stdout: b.String(), ExitCode: 1}
	}
	return ShellResult{Stdout: b.String()}
}

var sedRange = regexp.MustCompile(`^(\d+|\$)(?:,(\d+|\$))?p$`)

func (w *Workspace) sed(args []string, stdin string) ShellResult {
	set, operands := flags(args, "e")
	if has(set, "i") {
		return fail(1, "sed: cannot edit files: Read-only file system")
	}
	script, ok := set["e"]
	if !ok {
		if len(operands) == 0 {
			return fail(1, "usage: sed -n 'START,ENDp' [file]")
		}
		script, operands = operands[0], operands[1:]
	}
	match := sedRange.FindStringSubmatch(strings.TrimSpace(script))
	if !has(set, "n") || match == nil {
		return fail(1, "sed: only line ranges such as sed -n '1,20p' are supported")
	}
	files, failure, ok := w.inputs("sed", operands, stdin)
	if !ok {
		return failure
	}
	var lines []string
	for _, f := range files {
		lines = append(lines, splitLines(f[1])...)
	}
	bound := func(value string) int {
		if value == "$" {
			return len(lines)
		}
		n, _ := strconv.Atoi(value)
		return n
	}
	start, end := bound(match[1]), bound(match[1])
	if match[2] != "" {
		end = bound(match[2])
	}
	start, end = max(start, 1), min(end, len(lines))
	if start > end {
		return ShellResult{}
	}
	return ShellResult{Stdout: joinLines(lines[start-1 : end])}
}
