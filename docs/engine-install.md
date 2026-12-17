# Standalone engine

This package runs the shared engine inside goplsd. It contains one
executable. You need Git and a Go SDK. The service runs without a
separate gopls installation.

For a published release, check the archive SHA-256 against the release
checksums and verify its provenance. Look for this exact ZIP in the
release's `acceptance.json` under `standalone.targets`. For a local
candidate, use the SHA-256 from the trusted build output. In either
case, check the source revision, SDK, signing status and embedded
modules in `manifest.json`. A local build can be unsigned.

From the extracted directory, start a foreground service with an absolute
Go command path. On Windows use `bin\goplsd.exe` and an absolute path
ending in `go.exe`.

```sh
./bin/goplsd serve --go /absolute/path/to/go
```

In another terminal, use `./bin/goplsd status --json` to check readiness.
Stop the foreground service before installing a managed service. Use these
commands only if you want to install it for your current user.

```sh
./bin/goplsd daemon install --go /absolute/path/to/go
./bin/goplsd daemon start
./bin/goplsd daemon doctor --json
```

For an update, run the new binary with `daemon update`. By default the
engine shares package analysis between worktrees. To opt out, pass
`--share-packages=false` on serve, install, and each update. Before
migrating from v0.1.0, remove `moveType` and `moveDeclaration` from
profiles and editor settings. The v0.25 core no longer accepts them.
Changing builds
starts a new index cache namespace. A rollback restores the previous
version's engine mode and sharing setting. Keep its original files.
Use `daemon stop` and `daemon uninstall` to remove the managed service.
