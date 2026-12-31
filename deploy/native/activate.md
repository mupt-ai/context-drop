# Offline native release selection

Use Python 3.8+ on the staged Linux VM. Keep intake closed, fence all service starts and exclude other release writers throughout. The directory lock serializes this tool only. Verify separately that the unit uses `/opt/cdrop/current/bin/cdrop-server` and its account can execute the binary. The tool only queries local systemd; it never starts or stops `cdrop-native.service`, runs a release, or changes routing.

Record both approved pins before activation. Each pin is the lowercase SHA-256 of the **binary**, not an archive. Retain both `/opt/cdrop/releases/<pin>/bin/cdrop-server` trees unchanged, root-owned and not writable by group or others. `current` must be a root-owned absolute symlink to the previous release directory. For first install use `none` as PREVIOUS and leave `current` absent.

```text
python3 -I activate.py activate PREVIOUS NEW
python3 -I activate.py rollback PREVIOUS NEW
```

Use the same pair in the same order. Preview the intended action first; rollback requires NEW to be current. Both commands default to read-only validation, including both pins and an inactive, dead unit with no pending job. Only after independent offline confirmation, append `--apply --confirm-offline` as root. Activation atomically replaces the link. Rollback restores the previous link or removes it for first install.

On error or interruption keep the VM fenced and inspect `current` and unit state before retrying: the link change may have committed before a final check failed. Never infer a rollback pin from directory order. This reverses only release selection, not migrations, data or external effects. See [hosting gates](hosting.md) before any separate startup or cutover.
