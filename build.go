package gocker

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// BuildOptions controls `gocker build`.
type BuildOptions struct {
	ContextDir string
	Dockerfile string            // -f; empty means Dockerfile/Gockerfile in context
	Tag        string            // -t (required)
	BuildArgs  map[string]string // --build-arg
	Target     string            // --target stage
	NoCache    bool
}

type buildStage struct {
	index      int
	name       string
	from       string
	rootfs     string
	exec       map[string]bool
	env        []string
	args       map[string]string
	workdir    string
	user       string
	cmd        []string
	entrypoint []string
	labels     map[string]string
	exposed    []string
	volumes    []string
	shell      []string
	stopSignal string
	onbuild    []Instruction
}

type builder struct {
	root       string
	contextDir string
	workDir    string
	out        io.Writer
	tag        string
	target     string
	buildArgs  map[string]string
	globalArgs map[string]string
	stages     []*buildStage
	stageNames map[string]*buildStage
	ignore     *ignoreRules
	step       int
	total      int

	// Engine state, created lazily on the first RUN.
	ctx        context.Context
	cli        *client.Client
	id         string
	runs       int
	tempImages []string
	warn       *warnOnce
}

// Build parses a Dockerfile-compatible file, materializes the final stage in
// the local store, and returns its metadata. RUN steps execute through the
// Docker Engine: the stage rootfs is uploaded as a throwaway image, the
// command runs in a container, the result is committed, and the committed
// layers are extracted back into the stage rootfs.
func Build(opts BuildOptions, out io.Writer) (*ImageMeta, error) {
	if opts.Tag == "" {
		return nil, fmt.Errorf("a tag is required (use -t NAME)")
	}
	root, err := Root()
	if err != nil {
		return nil, err
	}
	if root, err = filepath.Abs(root); err != nil {
		return nil, err
	}
	ctxDir, err := filepath.Abs(opts.ContextDir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(ctxDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("context %s is not a directory", opts.ContextDir)
	}

	df := opts.Dockerfile
	if df == "" {
		for _, name := range []string{"Dockerfile", "Gockerfile", "dockerfile", "gockerfile"} {
			p := filepath.Join(ctxDir, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				df = p
				break
			}
		}
		if df == "" {
			return nil, fmt.Errorf("no Dockerfile or Gockerfile found in %s", ctxDir)
		}
	} else if !filepath.IsAbs(df) {
		df = filepath.Join(ctxDir, df)
	}

	data, err := os.ReadFile(df)
	if err != nil {
		return nil, err
	}
	instrs, err := ParseDockerfile(data)
	if err != nil {
		return nil, err
	}
	if len(instrs) == 0 {
		return nil, fmt.Errorf("%s contains no instructions", df)
	}

	work := filepath.Join(root, "build", newID(8))
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}

	b := &builder{
		root:       root,
		contextDir: ctxDir,
		workDir:    work,
		out:        out,
		tag:        opts.Tag,
		target:     opts.Target,
		buildArgs:  opts.BuildArgs,
		globalArgs: map[string]string{},
		stageNames: map[string]*buildStage{},
		ignore:     loadIgnoreRules(ctxDir),
		ctx:        context.Background(),
		id:         newID(4),
		warn:       &warnOnce{out: out},
	}
	meta, err := b.run(instrs)
	b.cleanup()
	if err != nil {
		return nil, err
	}
	return meta, nil
}

// cleanup removes the build workspace and every throwaway image gocker pushed
// to the engine.
func (b *builder) cleanup() {
	if b.cli != nil {
		for _, tag := range b.tempImages {
			_ = engineRemoveImage(context.Background(), b.cli, tag, true)
		}
		b.cli.Close()
		b.cli = nil
	}
	if b.workDir != "" && dirExists(b.workDir) {
		_ = os.RemoveAll(b.workDir)
	}
}

func (b *builder) engine() (*client.Client, error) {
	if b.cli != nil {
		return b.cli, nil
	}
	cli, err := engineClient(b.ctx)
	if err != nil {
		return nil, err
	}
	b.cli = cli
	return cli, nil
}

func (b *builder) run(instrs []Instruction) (*ImageMeta, error) {
	b.total = len(instrs)
	var cur *buildStage
	for _, ins := range instrs {
		if ins.Cmd == "FROM" {
			if cur != nil && b.isTarget(cur) {
				break
			}
			b.printStep(ins)
			st, err := b.startStage(ins)
			if err != nil {
				return nil, err
			}
			cur = st
			continue
		}
		if cur == nil {
			if ins.Cmd == "ARG" {
				b.printStep(ins)
				if err := b.globalArg(ins.Args); err != nil {
					return nil, fmt.Errorf("line %d: ARG: %w", ins.Line, err)
				}
				continue
			}
			return nil, fmt.Errorf("line %d: %s appears before FROM", ins.Line, ins.Cmd)
		}
		b.printStep(ins)
		if err := b.exec(cur, ins); err != nil {
			return nil, fmt.Errorf("line %d: %s: %w", ins.Line, ins.Cmd, err)
		}
	}
	if cur == nil {
		return nil, fmt.Errorf("no FROM instruction")
	}
	if b.target != "" && !b.isTarget(cur) {
		return nil, fmt.Errorf("target stage %q not found", b.target)
	}
	return b.export(cur)
}

func (b *builder) printStep(ins Instruction) {
	b.step++
	fmt.Fprintf(b.out, "Step %d/%d : %s\n", b.step, b.total, ins.String())
}

func (b *builder) isTarget(st *buildStage) bool {
	if b.target == "" {
		return false
	}
	return strings.EqualFold(b.target, st.name) || b.target == strconv.Itoa(st.index)
}

func (b *builder) startStage(ins Instruction) (*buildStage, error) {
	words, err := splitWords(ins.Args)
	if err != nil {
		return nil, err
	}
	var from, alias string
	i := 0
	for i < len(words) && strings.HasPrefix(words[i], "--") {
		flag := strings.TrimPrefix(words[i], "--")
		name, _, has := strings.Cut(flag, "=")
		if strings.EqualFold(name, "platform") {
			if !has {
				i++
			}
			i++
			continue
		}
		return nil, fmt.Errorf("unsupported FROM flag --%s", name)
	}
	if i >= len(words) {
		return nil, fmt.Errorf("FROM needs an image")
	}
	from = words[i]
	i++
	if i < len(words) {
		if !strings.EqualFold(words[i], "AS") || i+1 >= len(words) {
			return nil, fmt.Errorf("invalid FROM syntax")
		}
		alias = strings.ToLower(words[i+1])
		i += 2
	}
	if i != len(words) {
		return nil, fmt.Errorf("invalid FROM syntax")
	}
	from = expandVars(from, b.globalArgs)
	if alias != "" {
		if _, dup := b.stageNames[alias]; dup {
			return nil, fmt.Errorf("duplicate stage name %q", alias)
		}
	}

	st := &buildStage{
		index:  len(b.stages),
		name:   alias,
		from:   from,
		args:   map[string]string{},
		labels: map[string]string{},
		shell:  []string{"/bin/sh", "-c"},
		exec:   map[string]bool{},
		rootfs: filepath.Join(b.workDir, fmt.Sprintf("stage-%d", len(b.stages)), "rootfs"),
	}
	if err := os.MkdirAll(st.rootfs, 0o755); err != nil {
		return nil, err
	}

	var onbuild []Instruction
	if prev := b.lookupStage(from); prev != nil {
		cloneStageState(st, prev)
		onbuild = append(onbuild, prev.onbuild...)
		if err := copyTree(prev.rootfs, st.rootfs); err != nil {
			return nil, err
		}
		fmt.Fprintf(b.out, " ---> using stage %d (%s)\n", prev.index, from)
	} else if strings.EqualFold(from, "scratch") {
		fmt.Fprintf(b.out, " ---> FROM scratch\n")
	} else {
		ref, err := ParseRef(from)
		if err != nil {
			return nil, err
		}
		meta, baseRoot, err := resolveImageRootfs(b.root, ref, b.out)
		if err != nil {
			return nil, err
		}
		if meta.OS != "" && !strings.EqualFold(meta.OS, "linux") {
			return nil, engineOSError(ref.String(), meta.OS)
		}
		applyMetaToStage(st, meta)
		st.exec = imageExecList(b.root, ref, meta)
		onbuild = append(onbuild, metaOnBuild(meta)...)
		if err := copyTree(baseRoot, st.rootfs); err != nil {
			return nil, err
		}
		fmt.Fprintf(b.out, " ---> using %s\n", ref)
	}

	b.stages = append(b.stages, st)
	if alias != "" {
		b.stageNames[alias] = st
	}

	for _, ob := range onbuild {
		if err := b.exec(st, ob); err != nil {
			return nil, fmt.Errorf("ONBUILD %s: %w", ob.String(), err)
		}
	}
	return st, nil
}

func (b *builder) lookupStage(token string) *buildStage {
	if s, ok := b.stageNames[strings.ToLower(token)]; ok {
		return s
	}
	if n, err := strconv.Atoi(token); err == nil && n >= 0 && n < len(b.stages) {
		return b.stages[n]
	}
	return nil
}

func cloneStageState(dst, src *buildStage) {
	dst.env = append([]string(nil), src.env...)
	dst.exec = make(map[string]bool, len(src.exec))
	for k, v := range src.exec {
		dst.exec[k] = v
	}
	dst.workdir = src.workdir
	dst.user = src.user
	dst.cmd = append([]string(nil), src.cmd...)
	dst.entrypoint = append([]string(nil), src.entrypoint...)
	dst.labels = copyStringMap(src.labels)
	dst.exposed = append([]string(nil), src.exposed...)
	dst.volumes = append([]string(nil), src.volumes...)
	dst.shell = append([]string(nil), src.shell...)
	dst.stopSignal = src.stopSignal
	dst.onbuild = append([]Instruction(nil), src.onbuild...)
}

func applyMetaToStage(st *buildStage, meta *ImageMeta) {
	if meta == nil {
		return
	}
	st.env = append([]string(nil), meta.Env...)
	st.cmd = append([]string(nil), meta.Cmd...)
	st.entrypoint = append([]string(nil), meta.Entrypoint...)
	st.workdir = meta.WorkingDir
	st.user = meta.User
	st.labels = copyStringMap(meta.Labels)
	if st.labels == nil {
		st.labels = map[string]string{}
	}
	st.exposed = append([]string(nil), meta.ExposedPorts...)
	st.volumes = append([]string(nil), meta.Volumes...)
}

func metaOnBuild(meta *ImageMeta) []Instruction {
	var out []Instruction
	for _, raw := range meta.OnBuild {
		cmd, args := splitInstruction(strings.TrimSpace(raw))
		if cmd == "" {
			continue
		}
		out = append(out, Instruction{Cmd: cmd, Args: args})
	}
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func onbuildStrings(in []Instruction) []string {
	var out []string
	for _, ins := range in {
		out = append(out, ins.String())
	}
	return out
}

// runInEngine executes one RUN step. The stage rootfs is uploaded as a
// temporary image, a container runs the command on it, and the committed
// result replaces the stage rootfs.
func (b *builder) runInEngine(st *buildStage, argv []string) error {
	cli, err := b.engine()
	if err != nil {
		return err
	}
	b.runs++
	stepTag := fmt.Sprintf("gocker-build/%s/%d-%d", b.id, st.index, b.runs)
	commitTag := stepTag + "-commit"

	env := st.runEnv()
	wd := st.workdirOrDefault()

	layerFile := filepath.Join(b.workDir, fmt.Sprintf("snapshot-%d.tar", b.runs))
	diffID, _, err := rootfsLayerTar(st.rootfs, layerFile, st.exec)
	if err != nil {
		return err
	}
	defer os.Remove(layerFile)

	cfgJSON, err := buildConfigJSON(&ImageMeta{Env: env, WorkingDir: wd, User: st.user}, []string{diffID})
	if err != nil {
		return err
	}
	if err := imageLoadTar(b.ctx, cli, stepTag, cfgJSON, []string{layerFile}, []string{diffID}); err != nil {
		return err
	}
	b.tempImages = append(b.tempImages, stepTag)

	cfg := &container.Config{
		Image:        stepTag,
		Cmd:          argv,
		Env:          env,
		WorkingDir:   wd,
		User:         st.user,
		AttachStdout: true,
		AttachStderr: true,
		Labels:       map[string]string{"gocker.build": b.id},
	}
	hc := &container.HostConfig{NetworkMode: "host"}

	resp, err := cli.ContainerCreate(b.ctx, cfg, hc, nil, nil, "")
	if err != nil {
		return fmt.Errorf("create container for RUN: %w", err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = cli.ContainerRemove(rmCtx, resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		cancel()
	}()

	attach, err := cli.ContainerAttach(b.ctx, resp.ID, container.AttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		return fmt.Errorf("attach RUN container: %w", err)
	}
	defer attach.Close()

	if err := cli.ContainerStart(b.ctx, resp.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("start RUN container: %w", err)
	}

	copyDone := make(chan struct{})
	go func() {
		_, _ = stdcopy.StdCopy(b.out, b.out, attach.Reader)
		close(copyDone)
	}()

	statusCh, errCh := cli.ContainerWait(b.ctx, resp.ID, container.WaitConditionNotRunning)
	var exitCode int
	select {
	case werr := <-errCh:
		if werr != nil {
			return fmt.Errorf("wait for RUN container: %w", werr)
		}
		exitCode = 1
	case wr := <-statusCh:
		exitCode = int(wr.StatusCode)
	}
	select {
	case <-copyDone:
	case <-time.After(2 * time.Second):
		attach.Close()
		<-copyDone
	}
	if exitCode != 0 {
		return fmt.Errorf("command %q exited with code %d", strings.Join(argv, " "), exitCode)
	}

	if _, err := cli.ContainerCommit(b.ctx, resp.ID, container.CommitOptions{Reference: commitTag, Pause: false}); err != nil {
		return fmt.Errorf("commit RUN container: %w", err)
	}
	b.tempImages = append(b.tempImages, commitTag)

	return b.applyImageToStage(st, commitTag)
}

// applyImageToStage downloads an image from the engine and extracts its layers
// into a fresh copy of the stage rootfs.
func (b *builder) applyImageToStage(st *buildStage, tag string) error {
	rc, err := engineImageSave(b.ctx, b.cli, tag)
	if err != nil {
		return err
	}
	defer rc.Close()

	dir := filepath.Join(b.workDir, "save-"+newID(4))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	tr := tar.NewReader(rc)
	// Docker save emits either the classic layout (manifest.json plus
	// <hex>/layer.tar entries) or an OCI layout (index.json plus
	// blobs/sha256/<hex>), depending on the daemon's image store. Both are
	// accepted: every regular file is spooled to disk, then the layout is
	// resolved.
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read engine image %s: %w", tag, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(hdr.Name)
		p := filepath.Join(dir, fmt.Sprintf("f%03d", len(files)))
		f, err := os.Create(longPath(p))
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		files[name] = p
	}

	configName, layerNames, err := saveTarLayout(files)
	if err != nil {
		return fmt.Errorf("engine image %s: %w", tag, err)
	}
	cfgPath := files[configName]
	if cfgPath == "" {
		return fmt.Errorf("engine image %s has no config %s", tag, configName)
	}
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	var doc storedConfig
	if err := json.Unmarshal(cfgRaw, &doc); err != nil {
		return fmt.Errorf("parse engine image config %s: %w", tag, err)
	}
	if len(doc.RootFS.DiffIDs) != len(layerNames) {
		return fmt.Errorf("engine image %s has %d diff ids for %d layers", tag, len(doc.RootFS.DiffIDs), len(layerNames))
	}

	newRoot := st.rootfs + ".new"
	if err := os.MkdirAll(newRoot, 0o755); err != nil {
		return err
	}
	execs := map[string]bool{}
	for _, layer := range layerNames {
		p := files[layer]
		if p == "" {
			return fmt.Errorf("engine image %s is missing layer %s", tag, layer)
		}
		if err := applyLayer(p, newRoot, b.warn); err != nil {
			return fmt.Errorf("extract layer %s: %w", layer, err)
		}
		if err := collectExecPaths(p, execs); err != nil {
			return fmt.Errorf("scan layer %s: %w", layer, err)
		}
	}
	if err := os.RemoveAll(st.rootfs); err != nil {
		return err
	}
	if err := moveDir(newRoot, st.rootfs); err != nil {
		return err
	}
	st.exec = execs
	return nil
}

// saveTarLayout resolves a docker-save tar into the config file name and the
// ordered layer file names, using the OCI layout when present and the classic
// manifest.json otherwise.
func saveTarLayout(files map[string]string) (string, []string, error) {
	if p, ok := files["index.json"]; ok {
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", nil, err
		}
		var idx struct {
			Manifests []struct {
				Digest string `json:"digest"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(raw, &idx); err != nil {
			return "", nil, fmt.Errorf("parse index.json: %w", err)
		}
		if len(idx.Manifests) == 0 {
			return "", nil, fmt.Errorf("index.json lists no image")
		}
		mfName := blobName(idx.Manifests[0].Digest)
		mfPath := files[mfName]
		if mfPath == "" {
			return "", nil, fmt.Errorf("index.json references missing manifest %s", mfName)
		}
		raw, err = os.ReadFile(mfPath)
		if err != nil {
			return "", nil, err
		}
		var mf struct {
			Config struct {
				Digest string `json:"digest"`
			} `json:"config"`
			Layers []struct {
				Digest string `json:"digest"`
			} `json:"layers"`
		}
		if err := json.Unmarshal(raw, &mf); err != nil {
			return "", nil, fmt.Errorf("parse image manifest %s: %w", mfName, err)
		}
		if mf.Config.Digest == "" {
			return "", nil, fmt.Errorf("image manifest %s has no config", mfName)
		}
		layers := make([]string, 0, len(mf.Layers))
		for _, l := range mf.Layers {
			layers = append(layers, blobName(l.Digest))
		}
		return blobName(mf.Config.Digest), layers, nil
	}

	p, ok := files["manifest.json"]
	if !ok {
		return "", nil, fmt.Errorf("save tar has neither index.json nor manifest.json")
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", nil, err
	}
	var manifest []struct {
		Config string   `json:"Config"`
		Layers []string `json:"Layers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if len(manifest) == 0 {
		return "", nil, fmt.Errorf("manifest.json lists no image")
	}
	layers := make([]string, 0, len(manifest[0].Layers))
	for _, l := range manifest[0].Layers {
		layers = append(layers, path.Clean(l))
	}
	return path.Clean(manifest[0].Config), layers, nil
}

// blobName turns a digest ("sha256:abc") into its OCI blob path.
func blobName(digest string) string {
	if _, hexPart, ok := strings.Cut(digest, ":"); ok {
		return "blobs/sha256/" + hexPart
	}
	return path.Clean(digest)
}

func (b *builder) export(st *buildStage) (*ImageMeta, error) {
	ref, err := ParseRef(b.tag)
	if err != nil {
		return nil, err
	}
	meta := &ImageMeta{
		Ref:          ref.String(),
		Created:      time.Now(),
		OS:           "linux",
		Architecture: "amd64",
		Layers:       1,
		Env:          append([]string(nil), st.env...),
		Cmd:          append([]string(nil), st.cmd...),
		Entrypoint:   append([]string(nil), st.entrypoint...),
		WorkingDir:   st.workdir,
		User:         st.user,
		Labels:       copyStringMap(st.labels),
		ExposedPorts: append([]string(nil), st.exposed...),
		Volumes:      append([]string(nil), st.volumes...),
		OnBuild:      onbuildStrings(st.onbuild),
	}
	if meta.WorkingDir == "/" {
		meta.WorkingDir = ""
	}

	layerTmp := filepath.Join(b.workDir, "final-layer.tar")
	diffID, size, err := rootfsLayerTar(st.rootfs, layerTmp, st.exec)
	if err != nil {
		return nil, err
	}
	meta.LayerDigests = []string{diffID}
	meta.Size = size

	cfgJSON, err := buildConfigJSON(meta, []string{diffID})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(cfgJSON)
	meta.ConfigDigest = "sha256:" + hex.EncodeToString(sum[:])

	dir := ref.Dir(b.root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	blob := blobPath(b.root, diffID)
	if err := os.MkdirAll(filepath.Dir(blob), 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(layerTmp, blob); err != nil {
		if err := copyFile(layerTmp, blob); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfgJSON, 0o644); err != nil {
		return nil, err
	}
	if err := writeExecList(filepath.Join(dir, "exec.txt"), st.exec); err != nil {
		return nil, err
	}

	dest := filepath.Join(dir, "rootfs")
	if err := removeAllForce(dest); err != nil {
		return nil, err
	}
	if err := moveDir(st.rootfs, dest); err != nil {
		return nil, err
	}
	if err := saveImageMeta(dir, meta); err != nil {
		return nil, err
	}

	if b.cli != nil {
		if err := imageLoadTar(b.ctx, b.cli, ref.EngineTag(), cfgJSON, []string{blob}, []string{diffID}); err != nil {
			fmt.Fprintf(b.out, "gocker: warning: built image was not loaded into the engine: %v\n", err)
		}
	}

	fmt.Fprintf(b.out, "Successfully built %s\nSuccessfully tagged %s\n", shortDigest(meta.ConfigDigest), ref)
	return meta, nil
}
