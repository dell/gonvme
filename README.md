:lock: **Important Notice**

Starting with **Container Storage Module (CSM) 1.19**, the official GitHub repository is the [container-storage-modules](https://github.com/dell/container-storage-modules). The existing standalone GitHub repositories will be deprecated beginning with **CSM 1.21**.

| Current repo location | Monorepo location |
|----------------------|-------------------|
| [gonvme](https://github.com/dell/gonvme) | `src/gonvme` |

# gonvme
A portable go module for nvme operations

## Features
The following features are supported:
* Discover nvme targets provided by a specific portal, optionally log into each target
* Discover the nvme connectors defined on the local system
* Log into a specific portal/target
* Log out of a specific portal/target
* Resolve the nvme-cli binary from an optional configured path before the default locations

## Configurable nvme-cli binary path

`NewNVMe(opts map[string]string) *NVMe` accepts the optional key
`gonvme.NVMeCLIBinaryPath` (`"nvmecli_binary_path"`). The constructor signature is
unchanged and never fails; resolution happens once during construction.

Resolution order (first valid candidate wins, at most four filesystem checks):

1. The configured path, when non-empty.
2. `/sbin/nvme`, `/usr/sbin/nvme`, `/usr/local/sbin/nvme`.

All filesystem checks are performed under the `gonvme.ChrootDirectory` prefix; the
unprefixed path is stored in `NVMe.NVMeCommand` and used for every nvme-cli
invocation (`chroot <dir> <path> ...` when a chroot is configured).

Configured-path validation:

| Condition | Behavior |
|-----------|----------|
| Not absolute | Hard reject, no default fallback: `Configured nvme-cli path must be an absolute path (starting with /)` |
| Contains `..` | Hard reject, no default fallback: `Configured nvme-cli path contains path traversal component (..)` |
| Escapes the chroot after `filepath.Clean` | Hard reject, no default fallback: `Configured nvme-cli path escapes chroot root after canonicalization` |
| Symlink, directory, not executable, not found | ERROR log, fall back to defaults |

Duplicate and trailing separators are normalized (`/usr//sbin//nvme/` → `/usr/sbin/nvme`).
Default paths keep symlink-following `stat` semantics. After resolution, `<path> version`
runs with a 5-second timeout; failure is logged as a WARNING and never blocks.

### Consumer contract

* `(*NVMe).NVMeCLIResolution()` returns an `NVMeCLIResolution` with `ResolvedPath`,
  `Source` (`configured`/`default`), `ConfiguredPath`, `PathsChecked`, `Err`, and
  `HardRejected`.
* When no binary is available every nvme-cli method returns
  `ErrNVMeCLIUnavailable`: `NVMe operations unavailable: nvme-cli binary not found at any path`.
* When the configured path is hard-rejected, `Err` holds the validation error and
  nvme-cli methods return `NVMe operations unavailable: <validation error>`
  (`errors.Is` matches the validation error).
* GoNVMe never emits Kubernetes events; drivers own event emission.

