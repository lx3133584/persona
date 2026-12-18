#!/bin/bash
# Decides whether a version tag publishes Persona Link and whether Darwin CLI signing is available.
#
# A release never ships an unsigned or ad-hoc package as if it were final: each platform is built only when every
# signing credential it needs is configured. The caller passes "true"/"false" per credential (HAS_*), never a value.
# Missing credentials are not a failure: the hub image and GitHub Release are published, with each blocked signing
# result reported separately. Darwin CLI availability is independent of the Persona Link version and credential policy.
set -euo pipefail

tag="${RELEASE_TAG:?RELEASE_TAG is required}"
version="${tag#v}"
has() { [[ "${!1:-false}" == true ]]; }
out() { printf '%s=%s\n' "$1" "$2" >> "${GITHUB_OUTPUT:-/dev/stdout}"; }
say() {
  local message="$1" title="${2:-Persona Link}"
  printf '%s\n' "$message"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then printf -- '- %s\n' "$message" >> "$GITHUB_STEP_SUMMARY"; fi
  if [[ -n "${GITHUB_ACTIONS:-}" ]]; then printf '::notice title=%s::%s\n' "$title" "$message"; fi
}

missing_for() {
  local name missing=()
  for name in "$@"; do
    has "HAS_$name" || missing+=("$name")
  done
  printf '%s' "${missing[*]:-}"
}

darwin_cli=false
missing="$(missing_for MAC_CSC_LINK MAC_CSC_KEY_PASSWORD)"
if [[ -n "$missing" ]]; then
  say "Darwin CLI signing blocked: Environment secrets not configured: $missing." "Darwin CLI signing"
elif [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ || "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z.-]+$ ]]; then
  darwin_cli=true
  say "Darwin CLI signing: Developer ID certificate is configured for $version." "Darwin CLI signing"
else
  say "Darwin CLI signing blocked: tag $tag is not a semantic version." "Darwin CLI signing"
fi

mac_link=false
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-beta\.[0-9]+)?$ ]]; then
  say "Persona Link skipped: tag $tag is not v<major>.<minor>.<patch> or v<major>.<minor>.<patch>-beta.<N>."
else
  missing="$(missing_for PERSONA_LINK_BUNDLE_ID MAC_CSC_LINK MAC_CSC_KEY_PASSWORD APPLE_API_KEY APPLE_API_KEY_ID APPLE_API_ISSUER SPARKLE_EDDSA_PRIVATE_KEY SPARKLE_PUBLIC_ED_KEY)"
  if [[ -z "$missing" ]]; then
    mac_link=true
    say "Persona Link macOS bundle: building signed and notarized, version $version." "Persona Link"
  else
    say "Persona Link macOS bundle skipped: Environment secrets not configured: $missing." "Persona Link"
  fi
fi
out version "$version"
out darwin_cli "$darwin_cli"
out mac_link "$mac_link"
