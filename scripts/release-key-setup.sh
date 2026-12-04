#!/usr/bin/env bash
# One-time: makes the GPG key that signs the provider's releases, stores it as the
# GitHub secrets the release workflow reads, and prints the public key for the
# Terraform Registry (registry.terraform.io → your namespace → Settings → Signing keys).
#
#   scripts/release-key-setup.sh
#
# Asks for a passphrase (typed twice, not shown). Back up the key afterwards:
#   gpg --export-secret-keys --armor "$FPR" > somewhere-safe.asc
set -euo pipefail
REPO=m-akcan/terraform-provider-zektor
UID_="Zektor Terraform provider releases"

read -rsp "Passphrase for the signing key: " PASS; echo
read -rsp "Again: " PASS2; echo
[[ "$PASS" == "$PASS2" && -n "$PASS" ]] || { echo "The passphrases differ or are empty." >&2; exit 1; }

gpg --batch --pinentry-mode loopback --passphrase-fd 3 \
  --quick-generate-key "$UID_" rsa4096 sign 0 3<<<"$PASS"
FPR=$(gpg --list-secret-keys --with-colons "$UID_" | awk -F: '/^fpr:/ {print $10; exit}')
echo "Key: $FPR"

gpg --batch --pinentry-mode loopback --passphrase-fd 3 --armor --export-secret-keys "$FPR" 3<<<"$PASS" \
  | gh secret set GPG_PRIVATE_KEY --repo "$REPO"
printf '%s' "$PASS" | gh secret set PASSPHRASE --repo "$REPO"
unset PASS PASS2
echo "Secrets GPG_PRIVATE_KEY and PASSPHRASE set on $REPO."

gpg --armor --export "$FPR" > "$(dirname "$0")/../.signing-key.pub.asc"
echo
echo "Public key (paste it into the Registry's Signing keys; also in .signing-key.pub.asc):"
cat "$(dirname "$0")/../.signing-key.pub.asc"
