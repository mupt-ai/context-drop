# Build and smoke-test the Pi VM

The offline checks run without Incus. From the repository root run

```sh
(cd deploy/cloud/incus && python3 -B -m unittest -v)
```

The following commands **create resources**. Run them only on an authorized Linux Incus build host. Use Python 3.11+, Go matching go.mod, a local Incus remote named `local`, KVM, virtiofs, and a dedicated project with a default profile providing a NIC, no automatic snapshots and no attached host directories. Use a pool supporting custom filesystem volumes and snapshots. The build needs access to Debian and npm package sources. The smoke VM needs no external connectivity.

Use a clean checkout of the integrated commit, including the [guest installer](../guest/README.md) and inspector. Supply the full local project fingerprint of a pristine Debian 13 systemd VM image with incus-agent, no swap, and no credentials or cloud-init user data. Match the host, image and official Node 24 Linux tar.xz architecture. Verify the Node release checksums against the signed release manifest before setting NODE_SHA256.

```sh
python3 deploy/cloud/incus/image.py build \
  --project "$PROJECT" --pool "$POOL" --image "$DEBIAN_FINGERPRINT" \
  --arch amd64 --node "$NODE_ARCHIVE" --sha256 "$NODE_SHA256"
```

Use `--arch arm64` for arm64. The script builds a static Linux cdrop from the checkout, transfers only the binary, archive and four guest files, runs the installer, and publishes the stopped VM as an unaliased local image. Save the fingerprint printed by Incus as PI_FINGERPRINT. Record the git commit, base fingerprint, Go version, architecture and Node checksum alongside it. The guest installer pins Pi but resolves Debian packages and transitive npm dependencies at build time. For exact reuse retain the published image by fingerprint. Rebuilding against changing repositories can produce different images.

```sh
python3 deploy/cloud/incus/image.py smoke \
  --project "$PROJECT" --pool "$POOL" --image "$PI_FINGERPRINT"
```

Smoke uses a random VM and volume name, synthetic OpenCode and machine tokens and an unconnected loopback server. It runs bootstrap and the unprivileged inspector, writes file and session markers, shuts down, discards the VM and snapshots the volume. A fresh VM attaches the same writable volume and checks both markers, the absence of the previous tmpfs home and the absence of synthetic tokens in workspace file contents. This tests filesystem continuity. It never sends a model prompt or verifies a live server connection or Pi conversation. Both commands attempt cleanup on failure. If interrupted, check the project and temporary resource name printed at startup before manual cleanup. The published image remains available.

Set CONTEXT_DROP_VM_IMAGE to the tested fingerprint in the serving project. See [provider settings](../../../server/cloudvm/README.md) and [guest grant provisioning](../guest/README.md) for runtime configuration. Never supply grants, server environment files, or private keys to the image build.
