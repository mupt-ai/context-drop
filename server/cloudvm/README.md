# Pi VM lifecycle

Leave all provider variables unset to disable provisioning. Configure the server with the following settings to use Incus.

| Environment variable | Value |
| --- | --- |
| CONTEXT_DROP_VM_URL | HTTPS origin of a trusted Incus host |
| CONTEXT_DROP_VM_PROJECT | Dedicated project with its own profiles and custom volumes |
| CONTEXT_DROP_VM_POOL | Storage pool supporting VM disks, filesystem volumes and snapshots |
| CONTEXT_DROP_VM_IMAGE | Full lowercase SHA-256 fingerprint of the local guest image |
| CONTEXT_DROP_VM_CA | PEM file for the Incus server CA |
| CONTEXT_DROP_VM_CERT | PEM file for the project-scoped client certificate |
| CONTEXT_DROP_VM_KEY | Client private key file |

Use a single Incus host with transactional profile If-Match support, virtiofs and a default project profile providing an isolated NIC. Restrict traffic to prevent access to the control plane, metadata endpoints and other agents. Set storage quotas and disable automatic instance snapshots and backups. Reserve the cdrop- prefix for this service. Synchronize server clocks. All replicas must use the same project, host and pool.

Use the [Debian 13 image build and smoke test](../../deploy/cloud/incus/README.md) with incus-agent and the guest installer in deploy/cloud/guest. The agent must mount the custom filesystem at /workspace. Before bootstrap the provider verifies that mount, a tmpfs at /run and no active swap. Send credentials only through the guest command's stdin. Never store credentials on the workspace volume. Guest code with write access can persist anything it receives, so the guest must also keep secrets out of files and Pi transcripts.

Each ID has a permanent unattached profile containing lifecycle metadata. A five-minute lease serializes operations across replicas. Callbacks must respect their four-minute context and use the VM only during the callback. Sweep regularly to retry interrupted cleanup. Keep profiles for deleted agents to reject late sends.

Idle shutdown removes the root disk and snapshots only the workspace volume. Wake attaches the same writable volume to a new VM, preserving the working tree and session files. No RAM or running process survives. Kill removes the instance, idle snapshot and writable volume. A failed deletion remains pending for the next sweep.
