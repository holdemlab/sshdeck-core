#!/bin/sh
# Computes the next SemVer tag from Conventional Commits since the last vX.Y.Z
# tag and creates the tag + GitHub Release in one `gh release create` call.
#
# Bump rules (must match CONTRIBUTING.md, sections 3 and 7):
#   `type!:` / `type(scope)!:` header or `BREAKING CHANGE:` footer → major
#   feat                                                          → minor
#   fix / perf / revert                                           → patch
#   anything else (docs, style, refactor, test, chore, ci, ...)   → no tag
#
# When no vX.Y.Z tag exists yet, the first release v0.1.0 is created at HEAD
# regardless of commit types.
#
# Writes new_tag=<tag> (empty when skipped) to $GITHUB_OUTPUT when set, so the
# docker and deploy jobs run only for a new release.
#
# Env: GH_TOKEN (required unless DRY_RUN=1), DRY_RUN=1 to only print the tag.
set -eu

output() {
  [ -n "${GITHUB_OUTPUT:-}" ] && echo "new_tag=$1" >>"$GITHUB_OUTPUT"
  return 0
}

LAST_TAG="$(git tag -l 'v*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n1 || true)"
if [ -z "$LAST_TAG" ]; then
  echo "No vX.Y.Z tag found: creating the first release v0.1.0."
  NEW_TAG=v0.1.0
  echo "New tag: $NEW_TAG (first release)"
else
  RANGE="${LAST_TAG}..HEAD"
  SUBJECTS="$(git log "$RANGE" --format=%s)"
  BODIES="$(git log "$RANGE" --format=%b)"

  BUMP=""
  if printf '%s\n' "$SUBJECTS" | grep -Eq '^[a-z]+(\([^)]*\))?!:' ||
    printf '%s\n' "$BODIES" | grep -Eq '^BREAKING[ -]CHANGE:'; then
    BUMP=major
  elif printf '%s\n' "$SUBJECTS" | grep -Eq '^feat(\([^)]*\))?:'; then
    BUMP=minor
  elif printf '%s\n' "$SUBJECTS" | grep -Eq '^(fix|perf|revert)(\([^)]*\))?:'; then
    BUMP=patch
  fi

  echo "Last tag: $LAST_TAG"
  if [ -z "$BUMP" ]; then
    echo "No feat/fix/perf/revert/breaking commits since $LAST_TAG: skipping."
    output ""
    exit 0
  fi

  VERSION="${LAST_TAG#v}"
  MAJOR="${VERSION%%.*}"
  REST="${VERSION#*.}"
  MINOR="${REST%%.*}"
  PATCH="${REST#*.}"

  case "$BUMP" in
    major) MAJOR=$((MAJOR + 1)); MINOR=0; PATCH=0 ;;
    minor) MINOR=$((MINOR + 1)); PATCH=0 ;;
    patch) PATCH=$((PATCH + 1)) ;;
  esac
  NEW_TAG="v${MAJOR}.${MINOR}.${PATCH}"
  echo "New tag: $NEW_TAG (bump: $BUMP)"
fi

if [ "${DRY_RUN:-}" = "1" ]; then
  echo "DRY_RUN=1: not creating $NEW_TAG."
  exit 0
fi

gh release create "$NEW_TAG" --target "$(git rev-parse HEAD)" --title "$NEW_TAG" --generate-notes
echo "Created release $NEW_TAG"
output "$NEW_TAG"
