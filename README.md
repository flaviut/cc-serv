Status: personal experiment, do not use.

# cc-serv

Distributed C/C++ compilation for CMake/Ninja on Linux. Workers preprocess and
compile; each worker controls its own compile slots.

Clients normally find inputs by scanning includes instead of preprocessing.
Workers need bubblewrap and matching compiler paths, versions, and system
headers. Linking stays local.

## Run it

With Nix:

```sh
nix build
mkdir -p ~/.local/bin
ln -sfn "$(realpath result/bin/cc-serv)" ~/.local/bin/cc-serv
install -Dm644 result/lib/systemd/user/cc-serv.service \
  ~/.config/systemd/user/cc-serv.service
systemctl --user daemon-reload
systemctl --user enable --now cc-serv
```

Keep `result` as a Nix GC root while using this installation.

Configure a project, then build normally. The daemon compiles locally without a separate worker:

```sh
export CMAKE_C_COMPILER_LAUNCHER=cc-serv
export CMAKE_CXX_COMPILER_LAUNCHER=cc-serv
cmake -S . -B build -G Ninja
cmake --build build --parallel 64
```

For an existing build directory, set `CMAKE_C_COMPILER_LAUNCHER` and
`CMAKE_CXX_COMPILER_LAUNCHER` with `cmake -D`; the environment does not replace
cached settings. For distributed builds, set Ninja's parallelism above the
combined CPU count to leave room for jobs in transit. Limit links separately
with your project's Ninja pools.

## Remote machines

Start a worker on another machine:

```sh
CC_SERV_TOKEN=your-shared-token cc-serv worker -listen 0.0.0.0:8485
```

Set a comma-separated list of worker URLs and their shared token in
`~/.config/cc-serv/environment`:

```ini
CC_SERV_WORKERS=http://worker-host:8485
CC_SERV_TOKEN=your-shared-token
```

Restart `cc-serv.service` after changing that file. For a manually started
daemon, use `-worker URL` for each worker. Remote dispatch starts at a randomly
chosen worker. The daemon and workers size their compile pools from their own
CPU counts.

Use trusted clients and networks or encrypted tunnels. The HTTP listeners do
not provide TLS, and compiler identification runs client-selected executables.
The shared token is required for non-loopback listeners.

To wake sleeping workers on demand, set `services.cc-serv.wakeHook` in Home
Manager or pass `-wake-hook /path/to/executable` to `cc-serv daemon`. The hook
receives the unreachable worker's URL as its only argument. It runs at most
once per minute per worker, without holding up compilation.

## Current limits

Workers retain up to 4 GiB of file contents in `$XDG_CACHE_HOME/cc-serv`
(default `~/.cache/cc-serv`). Use `worker` with `-cache /path` or
`-cache-size BYTES` to change this; `-cache-size 0` disables storage.

Each admitted job transfers only contents missing from the selected worker.
Scans pick up modified headers and newly generated includes.
If the scanner cannot resolve a computed include, supported GCC jobs preprocess
directives locally and still compile remotely.

Snapshots use up to 1 GiB of temporary disk space on the client; returned files
are capped at 128 MiB. Extra inputs outside source/build and explicit include
directories need `cc-serv daemon -root /path`; escaping symlinks are rejected.

Response files, modules, split DWARF, coverage/profile outputs, and native CPU
flags fall back to local compilation. Compiler errors from remote builds are
reported without retrying. Killing Ninja without signalling its launchers leaves
in-flight compiles running.

For development, use `nix develop`, then `go build` and `go vet ./...`.
