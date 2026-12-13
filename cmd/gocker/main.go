package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"gocker"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(os.Args[2:])
	case "pull":
		err = cmdPull(os.Args[2:])
	case "build":
		err = cmdBuild(os.Args[2:])
	case "images":
		err = cmdImages(os.Args[2:])
	case "ps":
		err = cmdPS(os.Args[2:])
	case "stats":
		err = cmdStats(os.Args[2:])
	case "stop":
		err = cmdStop(os.Args[2:])
	case "rm":
		err = cmdRm(os.Args[2:])
	case "rmi":
		err = cmdRmi(os.Args[2:])
	case "logs":
		err = cmdLogs(os.Args[2:])
	case "version":
		fmt.Println("gocker", gocker.Version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "gocker: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "gocker:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`gocker - a tiny container runtime for Windows, backed by the Docker Engine

Usage:
  gocker run [flags] IMAGE [COMMAND [ARG...]]
  gocker build [flags] [CONTEXT]
  gocker pull IMAGE
  gocker images
  gocker ps [-a]
  gocker stats CONTAINER
  gocker stop [-t SECONDS] CONTAINER
  gocker rm [-f] CONTAINER
  gocker rmi [-f] IMAGE
  gocker logs [-f] [--tail N] CONTAINER
  gocker version

Run flags:
  -d, --detach          run in the background
  -i, --interactive     keep stdin open
  -t, --tty             allocate a pseudo-TTY (use -it for an interactive shell)
      --name NAME       container name
      --hostname NAME   container hostname
  -m, --memory SIZE     memory limit (e.g. 256m, 1g)
      --cpus N          CPU limit (e.g. 0.5)
      --pids N          max number of processes
  -e, --env KEY=VALUE   set an environment variable (repeatable)
  -w, --workdir DIR     working directory
      --net MODE        host or none (default host)
      --rm              remove the container when it exits

Build flags:
  -t, --tag NAME        name (and optional :tag) for the built image
  -f, --file PATH       Dockerfile/Gockerfile to use (default: auto-detect)
      --build-arg K=V   set a build-time variable (repeatable)
      --target STAGE    stop after this stage
      --no-cache        accepted for compatibility (no layer cache yet)

Examples:
  gocker pull alpine
  gocker run --rm alpine echo hello
  gocker run -it --rm alpine sh
  gocker build -t myimage:latest .
  gocker ps -a
  gocker logs -f myimage

Images are stored under %LOCALAPPDATA%\gocker (or GOCKER_ROOT) and are run
through a running Docker Desktop with the Linux engine. RUN steps in a build
execute in throwaway engine containers; COPY and filesystem work happen in the
local store.
`)
}

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// normalizeShortFlags expands combined boolean short options (-it, -dit) into
// separate flags, while leaving flag values and the container command intact.
func normalizeShortFlags(args []string) []string {
	takesValue := map[string]bool{
		"e": true, "env": true, "m": true, "memory": true, "name": true,
		"hostname": true, "cpus": true, "pids": true, "w": true, "workdir": true,
		"net": true, "rootfs": true,
	}

	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}

		if strings.HasPrefix(a, "--") {
			out = append(out, a)
			if !strings.Contains(a, "=") && takesValue[strings.TrimPrefix(a, "--")] && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}

		if len(a) > 1 && a[0] == '-' && a != "-" {
			name := a[1:2]
			if takesValue[name] {
				out = append(out, a)
				if len(a) == 2 && i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
				continue
			}
			allBools := len(a) > 2
			for _, c := range a[1:] {
				if !strings.ContainsRune("dit", c) {
					allBools = false
					break
				}
			}
			if allBools {
				for _, c := range a[1:] {
					out = append(out, "-"+string(c))
				}
				continue
			}
			out = append(out, a)
			continue
		}

		// First positional is the image; the rest is the container command.
		out = append(out, args[i:]...)
		break
	}
	return out
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var (
		opt  gocker.RunOptions
		envs listFlag
	)
	fs.BoolVar(&opt.Detach, "d", false, "run in the background")
	fs.BoolVar(&opt.Detach, "detach", false, "run in the background")
	fs.BoolVar(&opt.Interactive, "i", false, "keep stdin open")
	fs.BoolVar(&opt.Interactive, "interactive", false, "keep stdin open")
	fs.BoolVar(&opt.TTY, "t", false, "allocate a pseudo-TTY")
	fs.BoolVar(&opt.TTY, "tty", false, "allocate a pseudo-TTY")
	fs.StringVar(&opt.Name, "name", "", "container name")
	fs.StringVar(&opt.Hostname, "hostname", "", "container hostname")
	fs.StringVar(&opt.Memory, "m", "", "memory limit")
	fs.StringVar(&opt.Memory, "memory", "", "memory limit")
	fs.Float64Var(&opt.CPUs, "cpus", 0, "CPU limit")
	fs.IntVar(&opt.Pids, "pids", 0, "max processes")
	fs.Var(&envs, "e", "environment variable (repeatable)")
	fs.Var(&envs, "env", "environment variable (repeatable)")
	fs.StringVar(&opt.Workdir, "w", "", "working directory")
	fs.StringVar(&opt.Workdir, "workdir", "", "working directory")
	fs.StringVar(&opt.Network, "net", "host", "network mode: host or none")
	fs.BoolVar(&opt.Remove, "rm", false, "remove the container on exit")
	fs.StringVar(&opt.Rootfs, "rootfs", "", "not supported on Windows")

	if err := fs.Parse(normalizeShortFlags(args)); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) > 0 {
		opt.Image = rest[0]
		opt.Args = rest[1:]
	} else if opt.Rootfs == "" {
		return fmt.Errorf("usage: gocker run [flags] IMAGE [COMMAND...]")
	}
	opt.Env = envs
	if opt.TTY {
		opt.Interactive = true
	}

	res, err := gocker.Run(opt, os.Stdout)
	if err != nil {
		return err
	}
	if opt.Detach {
		fmt.Println(res.ID)
	} else if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker pull IMAGE")
	}
	_, err := gocker.Pull(fs.Arg(0), os.Stdout)
	return err
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	var (
		opt      gocker.BuildOptions
		tag      string
		file     string
		buildArg listFlag
	)
	fs.StringVar(&tag, "t", "", "name and optionally a tag")
	fs.StringVar(&tag, "tag", "", "name and optionally a tag")
	fs.StringVar(&file, "f", "", "Dockerfile/Gockerfile to use")
	fs.StringVar(&file, "file", "", "Dockerfile/Gockerfile to use")
	fs.Var(&buildArg, "build-arg", "set a build-time variable (repeatable)")
	fs.StringVar(&opt.Target, "target", "", "stop after this stage")
	fs.BoolVar(&opt.NoCache, "no-cache", false, "accepted for compatibility")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: gocker build [flags] [CONTEXT]")
	}
	opt.ContextDir = "."
	if fs.NArg() == 1 {
		opt.ContextDir = fs.Arg(0)
	}
	opt.Tag = tag
	opt.Dockerfile = file
	opt.BuildArgs = map[string]string{}
	for _, a := range buildArg {
		k, v, ok := strings.Cut(a, "=")
		if k == "" {
			return fmt.Errorf("invalid --build-arg %q", a)
		}
		if !ok {
			v = os.Getenv(k)
		}
		opt.BuildArgs[k] = v
	}

	_, err := gocker.Build(opt, os.Stdout)
	return err
}

func cmdImages(args []string) error {
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	images, err := gocker.ListImages(root)
	if err != nil {
		return err
	}
	if len(images) == 0 {
		fmt.Println("no images")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	fmt.Fprintln(w, "REF\tIMAGE ID\tSIZE\tCREATED")
	for _, img := range images {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", img.Ref, gocker.ShortDigest(img.ConfigDigest), gocker.HumanSize(img.Size), gocker.Ago(img.Created))
	}
	return w.Flush()
}

func cmdPS(args []string) error {
	fs := flag.NewFlagSet("ps", flag.ContinueOnError)
	all := fs.Bool("a", false, "show all containers")
	fs.BoolVar(all, "all", false, "show all containers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	ctx := context.Background()
	cli, err := gocker.DialEngine(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()

	containers, err := gocker.ListContainers(ctx, cli, root, *all)
	if err != nil {
		return err
	}
	if len(containers) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	fmt.Fprintln(w, "CONTAINER ID\tIMAGE\tCOMMAND\tSTATUS\tCREATED")
	for _, c := range containers {
		status := c.Status
		if c.Status == "exited" && c.ExitCode >= 0 {
			status = fmt.Sprintf("exited (%d)", c.ExitCode)
		}
		command := strings.Join(c.Cmd, " ")
		if len(command) > 30 {
			command = command[:27] + "..."
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", gocker.ShortID(c.ID), c.Image, command, status, gocker.Ago(c.Created))
	}
	return w.Flush()
}

func cmdStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker stats CONTAINER")
	}
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	ctx := context.Background()
	cli, err := gocker.DialEngine(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()

	c, st, err := gocker.ContainerStats(ctx, cli, root, fs.Arg(0))
	if err != nil {
		return err
	}
	limit := "unlimited"
	if st.MemoryMax > 0 {
		limit = gocker.HumanSize(st.MemoryMax)
	}
	fmt.Printf("%s  mem: %s / %s  cpu: %.2f%%\n",
		gocker.ShortID(c.ID), gocker.HumanSize(st.MemoryCurrent), limit, st.CPUPercent)
	return nil
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	timeout := fs.Int("t", 10, "seconds before SIGKILL")
	fs.IntVar(timeout, "time", 10, "seconds before SIGKILL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker stop [-t SECONDS] CONTAINER")
	}
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	ctx := context.Background()
	cli, err := gocker.DialEngine(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()

	return gocker.StopContainer(ctx, cli, root, fs.Arg(0), time.Duration(*timeout)*time.Second)
}

func cmdRm(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	force := fs.Bool("f", false, "force removal of a running container")
	fs.BoolVar(force, "force", false, "force removal of a running container")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker rm [-f] CONTAINER")
	}
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	ctx := context.Background()
	cli, err := gocker.DialEngine(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()

	return gocker.RemoveContainer(ctx, cli, root, fs.Arg(0), *force)
}

func cmdRmi(args []string) error {
	fs := flag.NewFlagSet("rmi", flag.ContinueOnError)
	force := fs.Bool("f", false, "force removal")
	fs.BoolVar(force, "force", false, "force removal")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker rmi [-f] IMAGE")
	}
	return gocker.RemoveImage(fs.Arg(0), *force)
}

func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("f", false, "follow log output")
	fs.BoolVar(follow, "follow", false, "follow log output")
	tail := fs.String("tail", "all", "number of lines from the end (or all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gocker logs [-f] [--tail N] CONTAINER")
	}
	root, err := gocker.Root()
	if err != nil {
		return err
	}
	ctx := context.Background()
	cli, err := gocker.DialEngine(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()

	return gocker.ContainerLogs(ctx, cli, root, fs.Arg(0), *follow, *tail, os.Stdout)
}
