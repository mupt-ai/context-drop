# Supervised hire credentials

Build with `go build -o bin/cdrop-hire-supervisor ./cmd/cdrop-hire-supervisor`.
Run one supervisor per hire in a trusted process separate from
`cdrop-hire-worker`. The supervisor has the full authority of the owner.
Use separate environments and process isolation. Never pass its session
to the worker, a model endpoint, command line arguments or logs.

1. As the owner, call `hires.workerKey` for the active hire. Store the
   returned bearer alone in a mode 0600 regular file in a private directory.
   Use a dedicated path per hire. Only the supervisor should write there.
2. Give both processes the same `SERVER_URL`, `HIRE_ID` and
   `HIRE_WORKER_KEY_FILE`. Share the directory read-only with the worker
   so it sees atomic renames. A bind mount of the file can pin an old inode.
3. Give only the supervisor a valid owner session in `HIRE_OWNER_SESSION`.
   Start it, then start the [worker](../../mods/hires/README.md#bundled-worker)
   with its usual model configuration and leave `HIRE_WORKER_KEY` unset.
   The original inline key mode still works for unsupervised runs.

The supervisor rotates immediately and every 30 minutes. Each bearer lasts
at most one hour. The owner calls `hires.rotateWorkerKey` through
`api.RotateWorkerKey(owner, id, current)`. The server compares the current
digest and replaces it once, preserving the credential ID for revocation.
Rotation disconnects old sockets. A paused worker can rotate and poll.
Firing, expiration or revoking the worker credential prevents renewal.
Ending the owner session stops future rotations once authentication fails.
To stop worker access immediately, revoke the worker credential itself.

## Recovery

SIGTERM allows an outstanding rotation to finish. On restart the supervisor
uses the file again. The worker rereads it on each call and waits up to
two seconds for a replacement after HTTP 401. Restart the worker if the
handoff took longer. If the supervisor lost the response, crashed between
commit and rename, or could not write the file, the previous key may
already be invalid. Stop both processes, revoke the hire's credential ID
through `auth.revoke` if still live, then provision a fresh key as above.
The supervisor never issues a replacement for a revoked or expired key.
