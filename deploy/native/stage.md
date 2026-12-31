# Offline VM staging

Use a trusted copy of `stage.py` as root on a dedicated Linux amd64 or arm64 VM with Python 3.9+ and modern systemd. Supply a local `package-native` Linux tar.gz and its independently trusted lowercase **archive** SHA-256. Keep both and this script revision for verification and removal.

The operator supplies `/etc/cdrop/native.conf`, a nonempty root-owned regular file (0600) in a root-controlled directory. Use systemd EnvironmentFile syntax and the runtime settings in [hosting.md](hosting.md). Staging checks metadata only; it never reads, copies or validates values. The unit forces loopback port 8080 and disables signup regardless of config.

```sh
python3 -I stage.py stage --package "$archive" --sha256 "$digest"
python3 -I stage.py verify --package "$archive" --sha256 "$digest"
```

Stage refuses existing release paths. Verify compares `/opt/cdrop/releases/<binary-sha256>/bin/cdrop-server` against the pinned package and the adjacent `cdrop-native.service` against the script template. This is not a startup or database check. Interrupted or modified releases require manual inspection if verification fails.

The operator separately owns installing the verified unit without overwriting an existing unit, reloading systemd, selecting `/opt/cdrop/current` as a direct symlink to the release directory, checking runtime config and database proxy readiness, and controlling systemd. Staging does none of these and changes no ingress. Serialize all operations with activation (exclusive flock on `/opt/cdrop` directory).

To discard an unused candidate only, first confirm no service or rollback plan depends on it:

```sh
python3 -I stage.py unstage --package "$archive" --sha256 "$digest"
```

Removal requires matching contents and refuses the current release. It leaves shared directories and operator config in place. It is not a live rollback.
