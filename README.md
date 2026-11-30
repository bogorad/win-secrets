# Win-Secrets

win-secrets mounts values from a SOPS-encrypted YAML file as read-only files on
Windows. Nested objects appear as directories under the mount's `secrets`
directory.

## Requirements

- WinFsp installed on Windows.
- A running WSL distribution with `sops` on the WSL user's path and access to
  the keys needed to decrypt the file.
- Go and `just` to build and deploy.

## Usage

```powershell
.\win-secrets.exe -secrets "$env:TMP\secrets.yaml" -mount C:\run
```

The defaults are `-wsl-distro NixOS`, `-wsl-user chuck`, `-secrets secrets.yaml`,
and `-mount /run`. Use `-help` to list the flags or `-version` to show the build
version. Use `-selftest` to decrypt once, check that a leaf can be read, and exit
without mounting. The self-test logs the byte count of the leaf.

The old `-keyservice` flag is accepted for existing scheduled tasks. It logs a
deprecation message and has no effect.

## Decryption and reload

At startup, win-secrets converts the Windows path with `wslpath -a` and runs
`sops decrypt --output-type json` in WSL. It keeps the decrypted tree in memory
and serves all keys from that tree for up to five minutes. A change to the
encrypted file triggers a debounced reload. After the cache expires, the next
lookup loads a fresh tree. Each WSL command has a 60-second timeout and reports
stderr on failure. Win-secrets writes no plaintext to disk.

## Build and deploy

From the Windows checkout, run `just build-release` to build `win-secrets.exe`.
Run `just test` to stop the `win-secrets` scheduled task, terminate any remaining
instances, run unit tests, copy the new binary to `C:\bin\win-secrets.exe`, and
restart the task.
