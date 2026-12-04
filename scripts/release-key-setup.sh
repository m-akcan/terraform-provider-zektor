#!/usr/bin/env bash
# One-time: makes the GPG key that signs the provider's releases (no passphrase: it
# only ever signs, and lives in this keyring and the repo secret), stores it as the
# GitHub secret GPG_PRIVATE_KEY the release workflow reads, and writes the public key
# for the Terraform Registry (your namespace → Settings → Signing keys) to
# .signing-key.pub.asc.
#
#   scripts/release-key-setup.sh
set -euo pipefail
REPO=m-akcan/terraform-provider-zektor
UID_="Zektor Terraform provider releases"
cd "$(dirname "$0")/.."

if ! gpg --list-secret-keys "$UID_" >/dev/null 2>&1; then
  gpg --batch --pinentry-mode loopback --passphrase '' --quick-generate-key "$UID_" rsa4096 sign 0
fi
FPR=$(gpg --list-secret-keys --with-colons "$UID_" | awk -F: '/^fpr:/ {print $10; exit}')
echo "Key: $FPR"

gpg --batch --armor --export-secret-keys "$FPR" | gh secret set GPG_PRIVATE_KEY --repo "$REPO"
echo "Secret GPG_PRIVATE_KEY set on $REPO."

gpg --armor --export "$FPR" > .signing-key.pub.asc
echo "Public key for the Registry: .signing-key.pub.asc"
