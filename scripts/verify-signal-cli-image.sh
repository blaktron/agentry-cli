#!/usr/bin/env bash
# Hold the CLI's pinned signal-cli image to its signature, as
# verify-gog-image.sh holds the Google Workspace server's.
#
# A Signal messenger's linked device keeps its keys on a volume that only
# this image's program opens, pulled by digest only, so the program that
# holds them is the bytes this pin names; this check makes sure the pin names
# bytes agentry-dockerimages' signal-cli workflow built from signal-cli's
# pinned release and signed. It reads DefaultSignalCLIImage from
# pkg/runner/policy/policy.go and runs `cosign verify` against that
# workflow's keyless identity on main. CI runs it on every pull request.
#
# Needs cosign and the network (the registry and Sigstore). Exit 0 when the
# pin verifies, 1 otherwise.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

IDENTITY=https://github.com/blaktron/agentry-dockerimages/.github/workflows/signal-cli.yaml@refs/heads/main
ISSUER=https://token.actions.githubusercontent.com

ref=$(sed -n 's/^[[:space:]]*DefaultSignalCLIImage[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' pkg/runner/policy/policy.go)
if ! [[ "$ref" =~ ^[a-z0-9./-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]]; then
	echo "::error::DefaultSignalCLIImage is not one name:tag@sha256:<digest> ref: '$ref'"
	exit 1
fi
digestRef="${ref%%:*}@${ref#*@}"
echo "verifying $digestRef"
echo "  as $IDENTITY"
if ! cosign verify "$digestRef" --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" >/dev/null; then
	echo "::error::the pinned signal-cli image $ref is not signed by the signal-cli workflow on main"
	exit 1
fi
echo "ok: the pinned signal-cli image is signed by the signal-cli workflow on main"
