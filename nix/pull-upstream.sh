#!/usr/bin/env bash
set -euo pipefail

# Update upstream exec driver files from the nomad repository.
#
# handle.go and state.go get a package rename only.
# driver.go is transformed into driver_upstream.go with nix-overridden
# declarations removed, so that only passthrough methods remain.

REF=v2.1.1
BASE_URL="https://github.com/hashicorp/nomad/raw/${REF}/drivers/exec"

cd "$(dirname "$0")"

echo "Fetching upstream exec driver @ ${REF}..."

# Portable in-place sed (works with both GNU sed and macOS BSD sed)
sed_in_place() {
    if sed --version >/dev/null 2>&1; then
        sed -i "$@"
    else
        sed -i '' "$@"
    fi
}

# handle.go and state.go: package rename only
for f in handle.go state.go; do
    curl -fsSL "${BASE_URL}/${f}" -o "${f}"
    sed_in_place 's/^package exec$/package nix/' "${f}"
    echo "  ${f} updated"
done

# driver.go -> driver_upstream.go
# Download, rename package, then strip declarations that nix overrides.
curl -fsSL "${BASE_URL}/driver.go" -o driver_upstream.go

sed_in_place 's/^package exec$/package nix/' driver_upstream.go

# Add header comment before package line
sed_in_place '/^package nix$/i\
// This file contains upstream exec driver methods that are used as-is by the\
// nix driver. It is generated from the upstream nomad exec driver and should\
// only need a package rename, pruning of nix-overridden declarations, and the\
// recovery logging adjustment in pull-upstream.sh when updating.\
' driver_upstream.go

# Remove declarations that nix overrides.
# We use go/ast-aware deletion via a simple sed-based approach:
# delete known const/var/type/func blocks by matching their boundaries.

# Helper: delete lines between two patterns (inclusive)
del_between() {
    local start="${1//\//\\/}" end="${2//\//\\/}" file="$3"
    sed_in_place "/${start}/,/${end}/d" "${file}"
}

# Delete the const block (pluginName, fingerprintPeriod, taskHandleVersion)
del_between '^const ($' '^)$' driver_upstream.go

# Delete the var block (PluginID, PluginConfig, pluginInfo, configSpec, taskConfigSpec, driverCapabilities)
del_between '^var ($' '^)$' driver_upstream.go

# Delete type declarations
del_between '^// Driver fork/execs' '^}$' driver_upstream.go  # Driver struct
del_between '^// Config is the driver' '^}$' driver_upstream.go  # Config struct
del_between '^func (c \*Config) validate' '^}$' driver_upstream.go  # Config.validate
del_between '^// TaskConfig is the driver' '^}$' driver_upstream.go  # TaskConfig struct
del_between '^func (tc \*TaskConfig) validate' '^}$' driver_upstream.go  # TaskConfig.validate
del_between '^// TaskState is the state' '^}$' driver_upstream.go  # TaskState struct
del_between '^type UserIDValidator' '^}$' driver_upstream.go  # UserIDValidator interface

# Delete function declarations that nix overrides
del_between '^// NewExecDriver' '^}$' driver_upstream.go  # NewExecDriver
del_between '^func (d \*Driver) PluginInfo' '^}$' driver_upstream.go
del_between '^func (d \*Driver) ConfigSchema' '^}$' driver_upstream.go
del_between '^func (d \*Driver) SetConfig' '^}$' driver_upstream.go
del_between '^func (d \*Driver) TaskConfigSchema' '^}$' driver_upstream.go
del_between '^// Capabilities is returned' '^}$' driver_upstream.go  # Capabilities
del_between '^func (d \*Driver) Fingerprint' '^}$' driver_upstream.go
del_between '^func (d \*Driver) handleFingerprint' '^}$' driver_upstream.go
del_between '^func (d \*Driver) buildFingerprint' '^}$' driver_upstream.go
del_between '^func (d \*Driver) StartTask' '^}$' driver_upstream.go

# Nomad attempts recovery even for completed tasks. It logs failures for running
# tasks itself, so the driver's reattachment diagnostic must not be error-level.
# Fail visibly if upstream changes the statement instead of silently losing this fix.
grep -Fq 'd.logger.Error("failed to reattach to executor", "error", err, "task_id", handle.Config.ID)' driver_upstream.go
sed_in_place 's/d.logger.Error("failed to reattach to executor"/d.logger.Debug("failed to reattach to executor"/' driver_upstream.go
sed_in_place '/d.logger.Debug("failed to reattach to executor"/i\
		// Nomad also recovers completed tasks whose executors are already gone.\
		// It logs recovery failures for running tasks itself; keep this diagnostic\
		// at debug level so successful prestart/batch tasks do not emit errors.
' driver_upstream.go

echo "  driver_upstream.go updated"

# Run goimports to fix imports
if command -v goimports &>/dev/null; then
    goimports -w driver_upstream.go handle.go state.go
    echo "  goimports applied"
else
    echo "  WARNING: goimports not found, imports may need manual cleanup"
fi

echo "Done. Review driver_upstream.go and run 'go build ./nix/' to verify."
