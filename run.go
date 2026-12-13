package gocker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
)

// RunOptions controls `gocker run`.
type RunOptions struct {
	Image       string
	Args        []string
	Detach      bool
	Name        string
	Hostname    string
	Memory      string
	CPUs        float64
	Pids        int
	Env         []string
	Workdir     string
	Network     string // host (default) | none
	Rootfs      string // rejected: there is no isolation layer to run it in
	Remove      bool
	Interactive bool
	TTY         bool
}

// RunResult is returned once the container has started (and, unless detached,
// exited).
type RunResult struct {
	ID       string
	ExitCode int
}

// Run creates a container in the Docker Engine and starts it. It is the
// Windows equivalent of the reference implementation's namespace/cgroup setup:
// the engine supplies the isolation, the host filesystem is never touched.
func Run(opts RunOptions, out io.Writer) (RunResult, error) {
	if opts.Rootfs != "" {
		return RunResult{}, fmt.Errorf("--rootfs is not supported on Windows: gocker runs images through the Docker Engine")
	}
	if strings.TrimSpace(opts.Image) == "" {
		return RunResult{}, fmt.Errorf("no image specified")
	}

	root, err := Root()
	if err != nil {
		return RunResult{}, err
	}
	ref, err := ParseRef(opts.Image)
	if err != nil {
		return RunResult{}, err
	}
	meta, _, err := resolveImageRootfs(root, ref, out)
	if err != nil {
		return RunResult{}, err
	}
	if meta.OS != "" && !strings.EqualFold(meta.OS, "linux") {
		return RunResult{}, engineOSError(ref.String(), meta.OS)
	}

	cmdArgs := resolveCmd(meta, opts.Args)
	if len(cmdArgs) == 0 {
		return RunResult{}, fmt.Errorf("no command specified for image %s", ref)
	}

	memBytes := int64(0)
	if opts.Memory != "" {
		memBytes, err = parseSize(opts.Memory)
		if err != nil {
			return RunResult{}, fmt.Errorf("--memory: %w", err)
		}
	}
	network := opts.Network
	if network == "" {
		network = "host"
	}
	if network != "host" && network != "none" {
		return RunResult{}, fmt.Errorf("--net must be host or none")
	}

	name := opts.Name
	if name == "" {
		name = "gocker-" + newID(6)
	}
	if err := validateContainerName(name); err != nil {
		return RunResult{}, err
	}

	ctx, cancel := engineContext()
	defer cancel()

	cli, err := engineClient(ctx)
	if err != nil {
		return RunResult{}, err
	}
	defer cli.Close()

	if err := ensureEngineImage(ctx, cli, root, ref, meta); err != nil {
		return RunResult{}, err
	}

	env := buildEnv(meta, opts.Env)
	workdir := opts.Workdir
	if workdir == "" {
		workdir = meta.WorkingDir
	}
	if workdir == "" {
		workdir = "/"
	}
	hostname := opts.Hostname
	if hostname == "" {
		hostname = name
	}

	labels := map[string]string{
		"gocker.managed": "true",
		"gocker.image":   ref.String(),
	}
	cfg := &container.Config{
		Image:        ref.EngineTag(),
		Cmd:          cmdArgs,
		Env:          env,
		WorkingDir:   workdir,
		User:         meta.User,
		Hostname:     hostname,
		Tty:          opts.TTY,
		OpenStdin:    opts.Interactive,
		StdinOnce:    opts.Interactive && !opts.Detach,
		AttachStdout: true,
		AttachStderr: true,
		Labels:       labels,
		ExposedPorts: portSet(meta.ExposedPorts),
		Volumes:      stringSet(meta.Volumes),
	}
	hc := &container.HostConfig{
		NetworkMode: container.NetworkMode(network),
		// Foreground containers are removed by Run once their exit code is
		// known; detached ones can rely on the engine's AutoRemove.
		AutoRemove: opts.Detach && opts.Remove,
	}
	if memBytes > 0 {
		hc.Memory = memBytes
	}
	if opts.CPUs > 0 {
		hc.NanoCPUs = int64(opts.CPUs * 1e9)
	}
	if opts.Pids > 0 {
		pids := int64(opts.Pids)
		hc.PidsLimit = &pids
	}

	createCtx, cancelCreate := context.WithTimeout(ctx, 2*time.Minute)
	resp, err := cli.ContainerCreate(createCtx, cfg, hc, nil, nil, name)
	cancelCreate()
	if err != nil {
		return RunResult{}, fmt.Errorf("create container: %w", err)
	}
	cleanup := func() {
		rmCtx, cancelRM := context.WithTimeout(context.Background(), 30*time.Second)
		_ = cli.ContainerRemove(rmCtx, resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		cancelRM()
	}

	state := &Container{
		ID:       resp.ID,
		Name:     name,
		Image:    ref.String(),
		Cmd:      cmdArgs,
		Status:   "running",
		ExitCode: -1,
		Created:  time.Now(),
		TTY:      opts.TTY,
	}

	if opts.Detach {
		if err := startContainer(ctx, cli, resp.ID); err != nil {
			cleanup()
			return RunResult{}, err
		}
		if err := SaveContainer(root, state); err != nil {
			fmt.Fprintf(os.Stderr, "gocker: warning: save state: %v\n", err)
		}
		return RunResult{ID: resp.ID}, nil
	}

	attach, err := cli.ContainerAttach(ctx, resp.ID, container.AttachOptions{
		Stream: true,
		Stdin:  opts.Interactive,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		cleanup()
		return RunResult{}, fmt.Errorf("attach container: %w", err)
	}
	defer attach.Close()

	if err := startContainer(ctx, cli, resp.ID); err != nil {
		cleanup()
		return RunResult{}, err
	}
	if err := SaveContainer(root, state); err != nil {
		fmt.Fprintf(os.Stderr, "gocker: warning: save state: %v\n", err)
	}

	if opts.Interactive {
		go func() {
			_, _ = io.Copy(attach.Conn, os.Stdin)
			_ = attach.CloseWrite()
		}()
	}

	// Ctrl+C forwards the stop to the engine, which sends SIGTERM/SIGKILL
	// inside the container.
	stopSignals := make(chan os.Signal, 1)
	signal.Notify(stopSignals, os.Interrupt)
	defer signal.Stop(stopSignals)
	done := make(chan struct{})
	go func() {
		select {
		case <-stopSignals:
			zero := 0
			_ = cli.ContainerStop(context.Background(), resp.ID, container.StopOptions{Timeout: &zero})
		case <-done:
		}
	}()

	statusCh, errCh := cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)

	// Read the attached stream in the background, like the docker CLI does:
	// the exit status decides when the container is done, and the stream is
	// closed afterwards rather than blocking on a final EOF.
	copyDone := make(chan struct{})
	go func() {
		if err := copyContainerOutput(out, attach.Reader, opts.TTY); err != nil && !errors.Is(err, io.EOF) {
			fmt.Fprintf(os.Stderr, "gocker: warning: read container output: %v\n", err)
		}
		close(copyDone)
	}()

	var exitCode int
	select {
	case werr := <-errCh:
		close(done)
		state.Status = "exited"
		state.ExitCode = 1
		state.Finished = time.Now()
		_ = SaveContainer(root, state)
		if werr != nil {
			attach.Close()
			<-copyDone
			return RunResult{ID: resp.ID, ExitCode: 1}, fmt.Errorf("wait for container: %w", werr)
		}
	case wr := <-statusCh:
		exitCode = int(wr.StatusCode)
	}
	close(done)

	// Let the last output flush; if the stream outlives the container (the
	// engine does not always send EOF promptly), close it.
	select {
	case <-copyDone:
	case <-time.After(2 * time.Second):
		attach.Close()
		<-copyDone
	}

	state.Status = "exited"
	state.ExitCode = exitCode
	state.Finished = time.Now()
	_ = SaveContainer(root, state)

	if opts.Remove {
		_ = RemoveContainer(context.Background(), cli, root, resp.ID, true)
	}
	return RunResult{ID: resp.ID, ExitCode: exitCode}, nil
}

func startContainer(ctx context.Context, cli *client.Client, id string) error {
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := cli.ContainerStart(startCtx, id, container.StartOptions{}); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	return nil
}

// copyContainerOutput relays a container's attached output, demultiplexing the
// stdout/stderr stream unless the container has a TTY (which sends raw bytes).
func copyContainerOutput(dst io.Writer, r io.Reader, tty bool) error {
	if tty {
		_, err := io.Copy(dst, r)
		return err
	}
	_, err := stdcopy.StdCopy(dst, dst, r)
	return err
}

func validateContainerName(name string) error {
	if name == "" {
		return fmt.Errorf("container name cannot be empty")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c == '_' || c == '.' || c == '-' ||
			c >= '0' && c <= '9' ||
			c >= 'a' && c <= 'z' ||
			c >= 'A' && c <= 'Z'
		if !ok {
			return fmt.Errorf("invalid container name %q: only letters, digits, '_', '.' and '-' are allowed", name)
		}
	}
	if name[0] == '-' || name[0] == '.' || name[0] == '_' {
		return fmt.Errorf("invalid container name %q: it must start with a letter or digit", name)
	}
	return nil
}

// resolveCmd combines the image entrypoint and command with the arguments
// given on the command line, like the reference implementation does.
func resolveCmd(img *ImageMeta, args []string) []string {
	if len(args) > 0 {
		return append(append([]string{}, img.Entrypoint...), args...)
	}
	return append(append([]string{}, img.Entrypoint...), img.Cmd...)
}

// buildEnv merges the image environment with -e flags, adding the defaults a
// container needs to be usable.
func buildEnv(img *ImageMeta, extra []string) []string {
	env := append([]string{}, img.Env...)
	index := map[string]int{}
	for i, e := range env {
		k, _, _ := strings.Cut(e, "=")
		index[k] = i
	}
	for _, e := range extra {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			v = os.Getenv(k)
		}
		if i, exists := index[k]; exists {
			env[i] = k + "=" + v
		} else {
			index[k] = len(env)
			env = append(env, k+"="+v)
		}
	}
	has := func(k string) bool { _, ok := index[k]; return ok }
	if !has("PATH") {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !has("HOME") {
		env = append(env, "HOME=/root")
	}
	if !has("TERM") {
		term := os.Getenv("TERM")
		if term == "" {
			term = "xterm"
		}
		env = append(env, "TERM="+term)
	}
	return env
}

// portSet converts "80/tcp" style strings into the map the engine expects.
func portSet(ports []string) map[nat.Port]struct{} {
	if len(ports) == 0 {
		return nil
	}
	out := make(map[nat.Port]struct{}, len(ports))
	for _, raw := range ports {
		num, proto, ok := strings.Cut(strings.TrimSpace(raw), "/")
		if !ok {
			proto = "tcp"
		}
		port, err := nat.NewPort(proto, num)
		if err != nil {
			continue
		}
		out[port] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
