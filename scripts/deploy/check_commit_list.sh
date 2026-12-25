#!/usr/bin/env bash
# Stops a release or a deploy whose checkout does not have everything that the list of commits its programs carry is made
# from (server/internal/update/lineage): the list would be written all the same, only short, and every computer on an
# older build would then be asked about and updated by nothing (docs/operations/node-update.md "Which build is newer").
# deploy.sh, publish.sh and build_hub_release.py run it before they write the list. Source without a repository has no
# list at all, which a build may do without.
set -euo pipefail
cd "$(dirname "$0")/../.."
git rev-parse --git-dir >/dev/null 2>&1 || exit 0
if [ "$(git rev-parse --is-shallow-repository)" = true ]; then
  echo "this checkout is a shallow clone: the build would not know which older builds it contains. Run: git fetch --unshallow --tags origin" >&2
  exit 2
fi
if [ -z "$(git tag --merged HEAD --list 'v[0-9]*')" ]; then
  echo "this checkout has no release tag (vX.Y.Z) in its history: the build would not know which releases it contains. Run: git fetch --tags origin" >&2
  exit 2
fi
