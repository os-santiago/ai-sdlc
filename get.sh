#!/usr/bin/env bash
# AI-SDLC pinned bootstrap (docs/quickstart.md#one-line-bootstrap).
#
#   curl -fsSL https://raw.githubusercontent.com/os-santiago/ai-sdlc/COMMIT/get.sh | bash -s -- --ref COMMIT quickstart
#   curl -fsSL https://github.com/os-santiago/ai-sdlc/releases/download/TAG/get.sh | bash -s -- quickstart   (stamped release asset)
#
# Fetches exactly one pinned revision of AI-SDLC (a shallow fetch of one
# release tag or one full commit, never a moving branch), checks that the
# fetched commit equals the expected full commit SHA, refuses on any
# mismatch, and then runs ./install.sh from that checkout with the remaining
# arguments. It needs bash, git and python3 (for install.sh), never sudo, and
# writes only the source directory (default
# ${XDG_DATA_HOME:-$HOME/.local/share}/ai-sdlc/source/COMMIT).
#
# Trust: the expected full commit SHA is the anchor. It comes from the
# release-stamped values below, or from --ref/--commit given by you (copied
# from the release notes or main). Nothing checks that the commit is on main:
# GitHub serves fork-network commits under this URL too. There is no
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
# or a test fixture; https:// or file:// only), printed with credentials redacted.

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
  command -v git >/dev/null 2>&1 || fail 'git-missing' 'git is required; install it with your package manager'
  # Git ignores the user's hooks, fsmonitor and submodule settings here, and
  # speaks only HTTPS (file:// only for an explicit file:// override, which
  # is how the tests and local mirrors work).
  GIT=(git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c submodule.recurse=false
       -c protocol.allow=never -c protocol.https.allow=always)
  case "$url" in
    https://*) ;;
    file://*) GIT+=(-c protocol.file.allow=always) ;;
    *) fail 'url-refused' 'AI_SDLC_GET_REPOSITORY_URL must be an https:// or file:// URL' ;;
  esac
  SHOWN_URL="$(redact "$url")"
  if [ "$url" != "$default_url" ]; then
    note "using repository URL $SHOWN_URL (AI_SDLC_GET_REPOSITORY_URL)"
  fi

  [ -n "$dir" ] || dir="${XDG_DATA_HOME:-$HOME/.local/share}/ai-sdlc/source/$commit"
  case "$dir" in /*) ;; *) dir="$PWD/$dir" ;; esac
  while [ "${#dir}" -gt 1 ] && [ "${dir%/}" != "$dir" ]; do dir="${dir%/}"; done

  if [ -e "$dir" ] || [ -L "$dir" ]; then
    verify_existing "$dir" "$commit"
    note "reusing verified source $dir at $commit"
  else
    fetch "$url" "$ref" "$commit" "$dir"
    note "fetched $ref and verified commit $commit into $dir"
  fi
  # Checked again right before use, whichever path got here.
  verify_checkout "$dir" "$commit"

  if [ "$verify_only" -eq 1 ]; then
    printf '%s\n' "$dir"
    return 0
  fi
  # Run from inside the verified directory, checked once more as ".": from
  # here on a rename of $dir or its parents cannot redirect what runs (and
  # check_ancestors leaves only this user's own processes able to do one).
  cd -- "$dir" || fail 'source-dir-race' "cannot enter $dir"
  [ "$(pwd -P)" = "$(cd -P -- "$dir" 2>/dev/null && pwd -P)" ] ||
    fail 'source-dir-race' "$dir changed while it was being entered"
  verify_checkout . "$commit"
  # Python never writes bytecode, and reads it only from a prefix that does
  # not exist (inside .git, checked absent above), so an in-tree __pycache__
  # (not covered by the status check) is never used.
  export PYTHONDONTWRITEBYTECODE=1 PYTHONPYCACHEPREFIX="$PWD/.git/$NO_PYCACHE"
  # Piped through bash, standard input is the script itself: give the
  # installer the terminal so quickstart can ask its questions.
  if [ ! -t 0 ] && { true </dev/tty; } 2>/dev/null; then
    exec bash ./install.sh "$@" </dev/tty
  fi
  exec bash ./install.sh "$@"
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

# A URL without any user:password@ part, for messages.
redact() { printf '%s' "$1" | sed -E 's#^([a-z]+://)[^/@]*@#\1REDACTED@#'; }

# The checkout about to run: a real directory (not a link) owned by this
# user, at exactly the expected commit, with a regular install.sh.
verify_checkout() {
  local dir="$1" commit="$2" head
  [ ! -L "$dir" ] && [ -d "$dir" ] && [ -O "$dir" ] && [ -d "$dir/.git" ] && [ ! -L "$dir/.git" ] ||
    fail 'source-dir-foreign' "$dir is not a checkout directory owned by you; remove it or choose --dir"
  head="$("${GIT[@]}" -C "$dir" rev-parse --verify 'HEAD^{commit}' 2>/dev/null)" ||
    fail 'source-dir-foreign' "$dir has no readable HEAD; remove it or choose --dir"
  [ "$head" = "$commit" ] ||
    fail 'source-dir-mismatch' "$dir is at $head, expected $commit; remove it or choose --dir"
  [ -f "$dir/install.sh" ] && [ ! -L "$dir/install.sh" ] ||
    fail 'installer-missing' "$dir has no regular install.sh"
  [ ! -e "$dir/.git/$NO_PYCACHE" ] && [ ! -L "$dir/.git/$NO_PYCACHE" ] ||
    fail 'source-dir-modified' "$dir/.git/$NO_PYCACHE exists; remove the checkout or choose --dir"
}

# Every directory from the filesystem root down to the parent (resolved
# physically, so a symlinked ~/.local/share is followed) must be owned by
# this user or root, and not writable by others unless sticky (like /tmp).
# Group write is fine only for the user's own private group (umask 002).
# Then no other user can rename or replace the checkout or its parents.
check_ancestors() {
  local path uid private=''
  path="$(cd -P -- "$1" 2>/dev/null && pwd -P)" ||
    fail 'source-dir-unsafe' "$1 is not a reachable directory; choose a --dir under your home"
  uid="$(id -u)"
  if [ "$(id -gn 2>/dev/null)" = "$(id -un 2>/dev/null)" ]; then private="$(id -g)"; fi
  while :; do
    [ -n "$(find "$path" -maxdepth 0 \( -user "$uid" -o -user 0 \) 2>/dev/null)" ] ||
      fail 'source-dir-unsafe' "$path is owned by another user; choose a --dir under your home"
    if [ -n "$(find "$path" -maxdepth 0 -perm -0002 ! -perm -1000 2>/dev/null)" ] ||
      { [ -n "$(find "$path" -maxdepth 0 -perm -0020 ! -perm -1000 2>/dev/null)" ] &&
        { [ -z "$private" ] || [ -z "$(find "$path" -maxdepth 0 -group "$private" 2>/dev/null)" ]; }; }; then
      fail 'source-dir-unsafe' "$path is writable by other users and not sticky; choose a --dir under your home"
    fi
    [ "$path" != / ] || break
    path="$(dirname -- "$path")"
  done
}

# An existing directory is reused only when it is exactly the expected,
# unmodified checkout; anything else is refused, never repaired or replaced.
# Ignored files count too, except __pycache__ (never read: PYTHONPYCACHEPREFIX).
verify_existing() {
  local dir="$1" commit="$2" changes
  check_ancestors "$(dirname -- "$dir")"
  verify_checkout "$dir" "$commit"
  changes="$("${GIT[@]}" -C "$dir" status --porcelain --ignored=matching --untracked-files=all |
    grep -Ev '^!! (.*/)?__pycache__/' || true)"
  [ -z "$changes" ] ||
    fail 'source-dir-modified' "$dir has local changes or extra files; remove it or choose --dir"
}

fetch() {
  local url="$1" ref="$2" commit="$3" dir="$4" parent tmp target actual
  parent="$(dirname -- "$dir")"
  (umask 077 && mkdir -p -- "$parent")
  check_ancestors "$parent"
  tmp="$(mktemp -d "$parent/.ai-sdlc-get.XXXXXX")"
  # Removed on every exit, so a refused or interrupted fetch leaves nothing.
  GET_TMP="$tmp"
  trap 'rm -rf -- "$GET_TMP"' EXIT
  "${GIT[@]}" init -q --template= -- "$tmp"
  "${GIT[@]}" -C "$tmp" remote add origin "$url"
  if is_sha "$ref"; then
    "${GIT[@]}" -C "$tmp" -c protocol.version=2 fetch -q --depth 1 --no-tags origin "$ref" ||
      fail 'fetch-failed' "could not fetch commit $ref from $SHOWN_URL"
    target='FETCH_HEAD'
  else
    "${GIT[@]}" -C "$tmp" -c protocol.version=2 fetch -q --depth 1 --no-tags origin "refs/tags/$ref:refs/tags/$ref" ||
      fail 'fetch-failed' "could not fetch tag $ref from $SHOWN_URL"
    target="refs/tags/$ref"
  fi
  actual="$("${GIT[@]}" -C "$tmp" rev-parse --verify "$target^{commit}")" ||
    fail 'fetch-failed' "$ref does not name a commit"
  [ "$actual" = "$commit" ] ||
    fail 'commit-mismatch' "$ref resolved to $actual, expected $commit; nothing was installed"
  "${GIT[@]}" -C "$tmp" -c advice.detachedHead=false checkout -q --detach "$actual"
  [ "$("${GIT[@]}" -C "$tmp" rev-parse HEAD)" = "$commit" ] ||
    fail 'commit-mismatch' "checked out commit differs from $commit"
  # rename(2) semantics, never "move into": GNU/uutils mv -T, else Python's
  # os.rename. Either fails if something appeared at $dir meanwhile; the
  # result is verified again (verify_checkout) before anything runs.
  if ! mv -T -- "$tmp" "$dir" 2>/dev/null; then
    if ! { [ -d "$tmp" ] && python3 -I -c 'import os, sys; os.rename(sys.argv[1], sys.argv[2])' "$tmp" "$dir" 2>/dev/null; }; then
      fail 'source-dir-race' "$dir appeared during the fetch; nothing was installed"
    fi
  fi
  trap - EXIT
}

GET_TMP=''
GIT=(git)
NO_PYCACHE='ai-sdlc-no-pycache'
SHOWN_URL=''
main "$@"
