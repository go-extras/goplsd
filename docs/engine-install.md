# Standalone engine candidate

This unsigned experimental bundle runs the shared engine inside goplsd.
It contains one executable. You need a Go SDK and Git on your machine.
Use the archive SHA-256 from the trusted build output and verify the
source revision, SDK and fork versions in `manifest.json` before use.
The current release qualification applies to the native packages only.

From the extracted directory, start a foreground service with an absolute
Go command path. On Windows use `bin\goplsd.exe` and an absolute path
ending in `go.exe`.

```sh
./bin/goplsd serve --engine --share-packages --go /absolute/path/to/go
```

In another terminal, use `./bin/goplsd status --json` to check readiness.
Stop the foreground service before installing a managed service. Use these
commands only if you want to install it for your current user.

```sh
./bin/goplsd daemon install --engine --share-packages --go /absolute/path/to/go
./bin/goplsd daemon start
./bin/goplsd daemon doctor --json
```

For an update, run the new binary with `daemon update --engine
--share-packages`. The engine is part of that binary. Changing builds
starts a new index cache namespace. A rollback restores the previous
version's engine mode and sharing setting. Keep its original files.
Use `daemon stop` and `daemon uninstall` to remove the managed service.
