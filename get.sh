#!/usr/bin/env bash
# AI-SDLC pinned bootstrap (docs/quickstart.md#one-line-bootstrap).
#
#   curl -fsSL https://github.com/os-santiago/ai-sdlc/releases/download/TAG/get.sh | bash -s -- quickstart
#   curl -fsSL https://raw.githubusercontent.com/os-santiago/ai-sdlc/COMMIT/get.sh | bash -s -- --ref COMMIT quickstart
#
# Fetches exactly one pinned revision of AI-SDLC (a shallow fetch of one
# release tag or one full commit, never a moving branch), checks that the
# fetched commit equals the expected full commit SHA, refuses on any
# mismatch, and then runs ./install.sh from that checkout with the remaining
# arguments. It needs bash, git and python3 (for install.sh), never sudo, and
# writes only the source directory (default
# ${XDG_DATA_HOME:-$HOME/.local/share}/ai-sdlc/source/COMMIT).
#
# Trust: the expected commit comes from the release-stamped values below, or
# from --commit/--ref given by you (copied from the release notes). The
# script and the release notes come from GitHub over TLS; there is no
# separate signature yet. See docs/quickstart.md#trust-chain.
#
# Options (before the installer command):
#   --ref REF       release tag (vX.Y.Z...) or full 40-hex commit to fetch
#   --commit SHA    expected full commit SHA; required with a tag unless stamped
#   --dir DIR       source directory (default above, one per commit)
#   --verify-only   fetch and verify, print the source directory, do not run install.sh
#   -h, --help      this help
# Environment: AI_SDLC_REF, AI_SDLC_COMMIT, AI_SDLC_SOURCE_DIR are the same
# as the options; AI_SDLC_GET_REPOSITORY_URL replaces the Git URL (a mirror
# or a test fixture), printed when it is not the default.

# Release stamping (tools/install_bootstrap_release.py) fills these two in
# the copy attached to a release; the file in the repository leaves them empty.
PINNED_REF=''
PINNED_COMMIT=''

# Everything runs inside main, called on the last line: a truncated download
# defines nothing and runs nothing.
main() {
  set -euo pipefail
  local default_url='https://github.com/os-santiago/ai-sdlc.git'
  local url="${AI_SDLC_GET_REPOSITORY_URL:-$default_url}"
  local ref="${AI_SDLC_REF:-}" commit="${AI_SDLC_COMMIT:-}" dir="${AI_SDLC_SOURCE_DIR:-}"
  local verify_only=0
  unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --ref) [ "$#" -ge 2 ] || fail 'usage' '--ref needs a value'; ref="$2"; shift 2 ;;
      --ref=*) ref="${1#--ref=}"; shift ;;
      --commit) [ "$#" -ge 2 ] || fail 'usage' '--commit needs a value'; commit="$2"; shift 2 ;;
      --commit=*) commit="${1#--commit=}"; shift ;;
      --dir) [ "$#" -ge 2 ] || fail 'usage' '--dir needs a value'; dir="$2"; shift 2 ;;
      --dir=*) dir="${1#--dir=}"; shift ;;
      --verify-only) verify_only=1; shift ;;
      -h|--help) usage; return 0 ;;
      --) shift; break ;;
      -*) fail 'usage' "unknown option $1 (bootstrap options come before the installer command)" ;;
      *) break ;;
    esac
  done

  # An explicit --ref replaces the stamped pin entirely; a stamped commit is
  # never paired with another ref.
  if [ -z "$ref" ]; then
    ref="$PINNED_REF"
    [ -n "$commit" ] || commit="$PINNED_COMMIT"
  fi
  [ -n "$ref" ] || fail 'ref-missing' 'no pinned revision: pass --ref TAG --commit SHA (from the release notes) or --ref FULL_COMMIT_SHA'
  if is_sha "$ref"; then
    [ -z "$commit" ] || [ "$commit" = "$ref" ] || fail 'commit-mismatch' "--commit $commit differs from --ref $ref"
    commit="$ref"
  elif is_tag "$ref"; then
    [ -n "$commit" ] || fail 'commit-missing' "tag $ref is not trusted alone (a tag can be moved): pass --commit FULL_SHA from the release notes"
  else
    fail 'ref-not-pinned' "$ref is neither a release tag (vX.Y.Z...) nor a full 40-hex commit; branches are refused"
  fi
  is_sha "$commit" || fail 'commit-invalid' 'the expected commit must be a full 40-hex lowercase SHA'
  if [ "$url" != "$default_url" ]; then
    note "using repository URL $url (AI_SDLC_GET_REPOSITORY_URL)"
  fi
  command -v git >/dev/null 2>&1 || fail 'git-missing' 'git is required; install it with your package manager'

  [ -n "$dir" ] || dir="${XDG_DATA_HOME:-$HOME/.local/share}/ai-sdlc/source/$commit"
  case "$dir" in /*) ;; *) dir="$PWD/$dir" ;; esac

  if [ -e "$dir" ]; then
    verify_existing "$dir" "$commit"
    note "reusing verified source $dir at $commit"
  else
    fetch "$url" "$ref" "$commit" "$dir"
    note "fetched $ref and verified commit $commit into $dir"
  fi

  if [ "$verify_only" -eq 1 ]; then
    printf '%s\n' "$dir"
    return 0
  fi
  [ -f "$dir/install.sh" ] || fail 'installer-missing' "$dir has no install.sh"
  # Piped through bash, standard input is the script itself: give the
  # installer the terminal so quickstart can ask its questions.
  if [ ! -t 0 ] && { true </dev/tty; } 2>/dev/null; then
    exec bash "$dir/install.sh" "$@" </dev/tty
  fi
  exec bash "$dir/install.sh" "$@"
}

usage() {
  cat <<'EOF_USAGE'
Usage: get.sh [--ref REF] [--commit SHA] [--dir DIR] [--verify-only] [INSTALLER ARGS...]

Fetch one pinned AI-SDLC revision, verify its commit, then run
./install.sh INSTALLER ARGS from it (for example: quickstart).

  --ref REF       release tag (vX.Y.Z...) or full 40-hex commit to fetch
  --commit SHA    expected full commit SHA; required with a tag unless stamped
  --dir DIR       source directory (default: one per commit under
                  ${XDG_DATA_HOME:-~/.local/share}/ai-sdlc/source/)
  --verify-only   fetch and verify, print the source directory, do not run install.sh
EOF_USAGE
}

note() { printf 'ai-sdlc get.sh: %s\n' "$1" >&2; }

fail() {
  printf 'ai-sdlc get.sh: refused (%s): %s\n' "$1" "$2" >&2
  exit 1
}

is_sha() { [[ "$1" =~ ^[0-9a-f]{40}$ ]]; }

is_tag() { [[ "$1" =~ ^v[0-9][0-9A-Za-z.+-]{0,63}$ ]]; }

# An existing directory is reused only when it is exactly the expected,
# unmodified checkout; anything else is refused, never repaired or replaced.
verify_existing() {
  local dir="$1" commit="$2" head
  [ -d "$dir/.git" ] && [ ! -L "$dir" ] ||
    fail 'source-dir-foreign' "$dir exists and is not an AI-SDLC checkout; remove it or choose --dir"
  head="$(git -C "$dir" rev-parse --verify 'HEAD^{commit}' 2>/dev/null)" ||
    fail 'source-dir-foreign' "$dir has no readable HEAD; remove it or choose --dir"
  [ "$head" = "$commit" ] ||
    fail 'source-dir-mismatch' "$dir is at $head, expected $commit; remove it or choose --dir"
  [ -z "$(git -C "$dir" status --porcelain --untracked-files=normal)" ] ||
    fail 'source-dir-modified' "$dir has local changes; remove it or choose --dir"
}

fetch() {
  local url="$1" ref="$2" commit="$3" dir="$4" parent tmp target actual
  parent="$(dirname -- "$dir")"
  mkdir -p -- "$parent"
  tmp="$(mktemp -d "$parent/.ai-sdlc-get.XXXXXX")"
  # Removed on every exit, so a refused or interrupted fetch leaves nothing.
  GET_TMP="$tmp"
  trap 'rm -rf -- "$GET_TMP"' EXIT
  git init -q -- "$tmp"
  git -C "$tmp" remote add origin "$url"
  if is_sha "$ref"; then
    git -C "$tmp" -c protocol.version=2 fetch -q --depth 1 --no-tags origin "$ref" ||
      fail 'fetch-failed' "could not fetch commit $ref from $url"
    target='FETCH_HEAD'
  else
    git -C "$tmp" -c protocol.version=2 fetch -q --depth 1 --no-tags origin "refs/tags/$ref:refs/tags/$ref" ||
      fail 'fetch-failed' "could not fetch tag $ref from $url"
    target="refs/tags/$ref"
  fi
  actual="$(git -C "$tmp" rev-parse --verify "$target^{commit}")" ||
    fail 'fetch-failed' "$ref does not name a commit"
  [ "$actual" = "$commit" ] ||
    fail 'commit-mismatch' "$ref resolved to $actual, expected $commit; nothing was installed"
  git -C "$tmp" -c advice.detachedHead=false checkout -q --detach "$actual"
  [ "$(git -C "$tmp" rev-parse HEAD)" = "$commit" ] ||
    fail 'commit-mismatch' "checked out commit differs from $commit"
  [ ! -e "$dir" ] || fail 'source-dir-race' "$dir appeared during the fetch; rerun"
  mv -- "$tmp" "$dir"
  trap - EXIT
}

GET_TMP=''
main "$@"
