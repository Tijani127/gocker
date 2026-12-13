# gocker

A tiny, self-contained container runtime for **Windows**, built on the Docker
Engine API.

gocker keeps its own image store, pulls images straight from registries with
plain HTTP, parses Dockerfiles itself, and materializes root filesystems in a
local directory. Where the original Linux design used namespaces, cgroups and
overlay mounts, this build hands containers to an already-running Docker
Engine (Docker Desktop with the **Linux** container engine) through
`github.com/docker/docker/client`.

No WSL2, no Linux tooling, no `syscall.Mount`: `gocker.exe` is a native
windows/amd64 binary.

## Requirements

- Windows 10/11, amd64.
- Go 1.26 or newer to build.
- Docker Desktop running with **Linux containers**. gocker refuses to run if
  the engine reports a non-Linux `OSType`, because every image it stores is a
  Linux image.

## Build

```powershell
go build -o gocker.exe ./cmd/gocker
```

## Usage

```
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
```

Run flags: `-d/--detach`, `-i/--interactive`, `-t/--tty` (so `-it` and `-dit`
work), `--name`, `--hostname`, `-m/--memory`, `--cpus`, `--pids`,
`-e/--env`, `-w/--workdir`, `--net host|none`, `--rm`.

Build flags: `-t/--tag`, `-f/--file`, `--build-arg`, `--target`,
`--no-cache` (accepted for compatibility; there is no layer cache yet).

Examples:

```powershell
gocker pull alpine
gocker run --rm alpine echo hello
gocker run -it --rm alpine sh
gocker run -d --name web --memory 64m --net none alpine sleep 300
gocker logs web
gocker stats web
gocker stop web
gocker rm web
gocker build -t myimage:latest .
```

## How it works

### Image store

The store lives in `GOCKER_ROOT`, else `%LOCALAPPDATA%\gocker`, else
`%USERPROFILE%\.gocker`:

```
images/<registry>/<repo>/<tag>/
    meta.json      image metadata (config digest, layers, env, cmd, ...)
    config.json    the untouched image config blob from the registry
    exec.txt       paths whose files carry an executable bit (see below)
    rootfs/        the flattened, extracted filesystem
blobs/sha256/<hex> content-addressed layer and config blobs
state/<id>.json    gocker-managed container records
```

### Pull

`gocker pull` speaks the registry v2 API directly: it solves the Bearer auth
challenge, selects the best platform from a manifest list (linux/amd64 first,
then windows/amd64 so Windows images can still be pulled and inspected),
verifies every blob's sha256 while downloading, reuses cached blobs, and
extracts layers with whiteout support. Device nodes and FIFOs are skipped with
a single warning; symlinks fall back to copying their target when Windows
refuses to create the link without Developer Mode or administrator rights.

### Run

`gocker run` never touches the host filesystem. It:

1. loads the image into the engine as a `docker save` tar (`ImageLoad`) unless
   the tag is already present,
2. creates a container with the image's env, cmd, entrypoint, workdir, user
   and exposed ports,
3. attaches, starts, and streams output back (demultiplexed unless `-t`),
4. forwards Ctrl+C as a stop, waits for exit, and returns the container's exit
   code.

Detached containers are started by the engine and recorded in `state/`.
`ps`, `logs`, `stats`, `stop` and `rm` all go through the Engine API, so the
numbers and the log stream are the real ones. `stats` takes two samples to
report a real CPU percentage and subtracts page cache from memory usage.
`gocker rmi` removes the tag from the engine and deletes the store entry.

### Build

The Dockerfile parser and the instruction set are the same as the reference:
`FROM` (with multi-stage and `--platform`), `ARG`, `ENV`, `LABEL`, `WORKDIR`,
`USER`, `RUN`, `COPY`, `ADD`, `CMD`, `ENTRYPOINT`, `SHELL`, `EXPOSE`,
`VOLUME`, `STOPSIGNAL`, `ONBUILD`, `HEALTHCHECK`, `MAINTAINER`.
`.dockerignore` is honored for local `COPY`/`ADD` sources.

`COPY`/`ADD`/`ENV`/`WORKDIR` and friends are applied directly to the stage
rootfs in the store. `RUN` is different: the stage rootfs is packed into a
throwaway layer, loaded into the engine as a temporary image, the command runs
in a container, the result is committed and exported with `ImageSave`, and its
layers are extracted back into a fresh stage rootfs. Temporary images are
removed when the build finishes. Both docker-save layouts are understood: the
classic one (`manifest.json`, `<hex>/layer.tar`) and the OCI one
(`index.json`, `blobs/sha256/<hex>`).

Because NTFS cannot store a POSIX executable bit, every image also keeps an
`exec.txt` list of the paths that were executable in its layers. Extracting an
image, committing a `RUN` result, and packing a layer tar all read and write
that list, so `/bin/sh` inside a rebuilt layer stays executable.

The final image is stored as a single uncompressed layer with a synthesized
config, and is also loaded into the engine under its tag.

## Windows-specific behavior

- `--rootfs DIR` is rejected: there is no isolation layer to run a host
  directory in.
- `COPY --chown` is parsed but ignored (Windows stores no uid/gid) with a
  warning; `--chmod` is honored where Windows can represent it.
- Device nodes and FIFOs from image layers are skipped.
- Symlinks and hard links fall back to copies when the platform refuses to
  create them.
- Image files are normalized to read-only or writable, because Windows file
  attributes cannot express POSIX permission bits; executable bits are tracked
  separately in `exec.txt` and replayed into layer tars.
- Long paths use the `\\?\` prefix internally.
- Directory moves retry and then fall back to a copy, because Windows
  sometimes answers `Access is denied` when a scanner holds the tree open.
- Non-Linux images (for example `mcr.microsoft.com/windows/servercore`) pull
  and inspect fine, but `run` and any `RUN` step refuse them with a clear
  error, since the engine runs Linux containers.

## Layout

```
cmd/gocker/main.go     CLI
engine.go              engine endpoint resolution, health gate, load/save
run.go                 gocker run
state.go               ps / stop / rm / logs / stats
build.go               build driver, RUN via the engine, export
build_instructions.go  instruction dispatch
copy.go                COPY/ADD, .dockerignore, archive extraction
dockerfile.go          Dockerfile parser
extract.go             layer extraction and whiteouts
registry.go            registry v2 client
pull.go                pull + store metadata
save.go                docker-save tar assembly
util.go, ref.go        helpers, image references
```

## Tests

```powershell
go test -count=1 ./...
```

The tests cover reference parsing, size parsing, Dockerfile parsing, variable
expansion, `.dockerignore`, path-escape rejection, whiteouts, symlink
resolution, save-tar assembly (including both the classic and OCI layouts and
the executable-bit replay), stats math, and the driver itself against an
`httptest` fake Engine API (endpoint resolution, the Linux-engine gate, the
unreachable-engine error, and that an upload's layer sha256 matches the config
diff id).
