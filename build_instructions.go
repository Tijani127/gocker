package gocker

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
)

func (b *builder) exec(st *buildStage, ins Instruction) error {
	switch ins.Cmd {
	case "ARG":
		return b.stageArg(st, ins.Args)
	case "ENV":
		return b.envInstruction(st, ins.Args)
	case "LABEL":
		return b.labelInstruction(st, ins.Args)
	case "WORKDIR":
		return b.workdirInstruction(st, ins.Args)
	case "USER":
		u := strings.TrimSpace(expandVars(ins.Args, b.vars(st)))
		if u == "" {
			return fmt.Errorf("USER needs a name")
		}
		st.user = u
		return nil
	case "RUN":
		return b.runInstruction(st, ins.Args)
	case "COPY":
		return b.copyAdd(st, ins, false)
	case "ADD":
		return b.copyAdd(st, ins, true)
	case "CMD":
		argv, err := commandArgv(ins.Args, st.shell)
		if err != nil {
			return err
		}
		st.cmd = argv
		return nil
	case "ENTRYPOINT":
		argv, err := commandArgv(ins.Args, st.shell)
		if err != nil {
			return err
		}
		st.entrypoint = argv
		return nil
	case "SHELL":
		argv, ok := parseJSONArray(ins.Args)
		if !ok || len(argv) == 0 {
			return fmt.Errorf("SHELL must be a JSON array of strings")
		}
		st.shell = argv
		return nil
	case "EXPOSE":
		return b.exposeInstruction(st, ins.Args)
	case "VOLUME":
		return b.volumeInstruction(st, ins.Args)
	case "STOPSIGNAL":
		st.stopSignal = strings.TrimSpace(expandVars(ins.Args, b.vars(st)))
		return nil
	case "ONBUILD":
		raw := strings.TrimSpace(ins.Args)
		if raw == "" {
			return fmt.Errorf("ONBUILD needs an instruction")
		}
		cmd, args := splitInstruction(raw)
		switch cmd {
		case "FROM", "MAINTAINER", "ONBUILD":
			return fmt.Errorf("ONBUILD %s is not allowed", cmd)
		}
		st.onbuild = append(st.onbuild, Instruction{Cmd: cmd, Args: args})
		return nil
	case "MAINTAINER", "HEALTHCHECK":
		// Accepted for compatibility; not represented in the image config.
		return nil
	default:
		return fmt.Errorf("unknown instruction %s", ins.Cmd)
	}
}

func validVarName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			if i == 0 && c >= '0' && c <= '9' {
				return false
			}
			continue
		}
		return false
	}
	return true
}

func (b *builder) globalArg(args string) error {
	words, err := splitWords(args)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return fmt.Errorf("ARG needs a name")
	}
	for _, w := range words {
		name, def, has := strings.Cut(w, "=")
		if !validVarName(name) {
			return fmt.Errorf("invalid argument name %q", name)
		}
		if v, ok := b.buildArgs[name]; ok {
			b.globalArgs[name] = v
		} else if has {
			b.globalArgs[name] = expandVars(def, b.globalArgs)
		} else {
			b.globalArgs[name] = ""
		}
	}
	return nil
}

func (b *builder) stageArg(st *buildStage, args string) error {
	words, err := splitWords(args)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return fmt.Errorf("ARG needs a name")
	}
	for _, w := range words {
		name, def, has := strings.Cut(w, "=")
		if !validVarName(name) {
			return fmt.Errorf("invalid argument name %q", name)
		}
		switch {
		case hasBuildArg(b.buildArgs, name):
			st.args[name] = b.buildArgs[name]
		case has:
			st.args[name] = expandVars(def, b.vars(st))
		default:
			st.args[name] = b.globalArgs[name]
		}
	}
	return nil
}

func hasBuildArg(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

func (b *builder) envInstruction(st *buildStage, args string) error {
	pairs, err := parseKeyValues(args)
	if err != nil {
		return err
	}
	vars := b.vars(st)
	for _, p := range pairs {
		setEnv(st, p[0], expandVars(p[1], vars))
	}
	return nil
}

func (b *builder) labelInstruction(st *buildStage, args string) error {
	pairs, err := parseKeyValues(args)
	if err != nil {
		return err
	}
	vars := b.vars(st)
	for _, p := range pairs {
		st.labels[p[0]] = expandVars(p[1], vars)
	}
	return nil
}

func (b *builder) workdirInstruction(st *buildStage, args string) error {
	wd := strings.TrimSpace(expandVars(args, b.vars(st)))
	if wd == "" {
		return fmt.Errorf("WORKDIR needs a path")
	}
	if !strings.HasPrefix(wd, "/") {
		base := st.workdir
		if base == "" {
			base = "/"
		}
		wd = path.Join(base, wd)
	}
	wd = cleanContainerPath(wd)
	st.workdir = wd
	return mkdirContainer(st.rootfs, wd, 0o755)
}

func (b *builder) exposeInstruction(st *buildStage, args string) error {
	words, err := splitWords(args)
	if err != nil {
		return err
	}
	vars := b.vars(st)
	for _, w := range words {
		w = strings.ToLower(strings.TrimSpace(expandVars(w, vars)))
		if w == "" {
			continue
		}
		if !strings.Contains(w, "/") {
			w += "/tcp"
		}
		if !containsString(st.exposed, w) {
			st.exposed = append(st.exposed, w)
		}
	}
	return nil
}

func (b *builder) volumeInstruction(st *buildStage, args string) error {
	var items []string
	if strings.HasPrefix(strings.TrimSpace(args), "[") {
		arr, ok := parseJSONArray(args)
		if !ok {
			return fmt.Errorf("VOLUME has invalid JSON syntax")
		}
		items = arr
	} else {
		words, err := splitWords(args)
		if err != nil {
			return err
		}
		items = words
	}
	vars := b.vars(st)
	for _, v := range items {
		v = cleanContainerPath(expandVars(v, vars))
		if !containsString(st.volumes, v) {
			st.volumes = append(st.volumes, v)
		}
	}
	return nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func parseKeyValues(args string) ([][2]string, error) {
	words, err := splitWords(args)
	if err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, fmt.Errorf("expected key=value")
	}
	if strings.Contains(words[0], "=") {
		pairs := make([][2]string, 0, len(words))
		for _, w := range words {
			k, v, ok := strings.Cut(w, "=")
			if !ok || k == "" {
				return nil, fmt.Errorf("invalid key=value %q", w)
			}
			pairs = append(pairs, [2]string{k, v})
		}
		return pairs, nil
	}
	if len(words) < 2 {
		return nil, fmt.Errorf("expected %q followed by a value", words[0])
	}
	return [][2]string{{words[0], strings.Join(words[1:], " ")}}, nil
}

func setEnv(st *buildStage, k, v string) {
	for i, e := range st.env {
		if key, _, ok := strings.Cut(e, "="); ok && key == k {
			st.env[i] = k + "=" + v
			return
		}
	}
	st.env = append(st.env, k+"="+v)
}

func (b *builder) vars(st *buildStage) map[string]string {
	v := make(map[string]string, len(st.args)+len(st.env))
	for k, val := range st.args {
		v[k] = val
	}
	for _, e := range st.env {
		k, val, ok := strings.Cut(e, "=")
		if ok {
			v[k] = val
		}
	}
	return v
}

func (st *buildStage) runEnv() []string {
	env := append([]string(nil), st.env...)
	have := map[string]bool{}
	for _, e := range st.env {
		k, _, _ := strings.Cut(e, "=")
		have[k] = true
	}
	var names []string
	for k := range st.args {
		if !have[k] {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, k := range names {
		env = append(env, k+"="+st.args[k])
	}
	if !envHas(env, "PATH") {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !envHas(env, "HOME") {
		env = append(env, "HOME=/root")
	}
	return env
}

func envHas(env []string, key string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, key+"=") {
			return true
		}
	}
	return false
}

func commandArgv(args string, shell []string) ([]string, error) {
	t := strings.TrimSpace(args)
	if t == "" {
		return nil, fmt.Errorf("empty command")
	}
	if strings.HasPrefix(t, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(t), &arr); err != nil {
			return nil, fmt.Errorf("invalid JSON command: %w", err)
		}
		if len(arr) == 0 {
			return nil, fmt.Errorf("empty command")
		}
		return arr, nil
	}
	if len(shell) == 0 {
		shell = []string{"/bin/sh", "-c"}
	}
	return append(append([]string(nil), shell...), t), nil
}

func runArgv(args string, shell []string) ([]string, error) {
	t := strings.TrimSpace(args)
	for strings.HasPrefix(t, "--") {
		word, rest, _ := strings.Cut(t, " ")
		name, _, _ := strings.Cut(strings.TrimPrefix(word, "--"), "=")
		switch strings.ToLower(name) {
		case "mount", "network", "security", "device":
			t = strings.TrimSpace(rest)
		default:
			return nil, fmt.Errorf("unsupported RUN flag --%s", name)
		}
	}
	if t == "" {
		return nil, fmt.Errorf("RUN needs a command")
	}
	if strings.HasPrefix(t, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(t), &arr); err != nil {
			return nil, fmt.Errorf("invalid JSON RUN: %w", err)
		}
		if len(arr) == 0 {
			return nil, fmt.Errorf("empty RUN command")
		}
		return arr, nil
	}
	if len(shell) == 0 {
		shell = []string{"/bin/sh", "-c"}
	}
	return append(append([]string(nil), shell...), t), nil
}

func (b *builder) runInstruction(st *buildStage, args string) error {
	argv, err := runArgv(args, st.shell)
	if err != nil {
		return err
	}
	return b.runInEngine(st, argv)
}

// execArgv is the command used for a RUN step: the stage's shell form or the
// exec form, exactly as runArgv decided.
func (st *buildStage) workdirOrDefault() string {
	if st.workdir == "" {
		return "/"
	}
	return st.workdir
}
