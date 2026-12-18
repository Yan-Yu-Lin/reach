#!/usr/bin/env bash
set -Eeuo pipefail

# Deploy from a workstation to a configured hub.
# Set REACH_DEPLOY_HOST to the SSH alias for your hub.
# Runs deploy on the hub from its own git clone; the hub builds and swaps
# reachd, the carrier and the dashboard.
#
# REACH_PUBLISH_AGENT_RELEASE (default 0) - server-only deploy (Stage 4).
#   0: no agent is built, signed, uploaded or published; the hub's current
#      agent release, setup.sh/ps1 and latest pointers stay as they are.
#   1: also build/sign every agent artifact locally, upload them and publish
#      (Stage 5; needs the release signing key). Linux, macOS and Windows
#      agents. Order (astra Stage 5 P1-01):
#        1. build, sign, render setup.sh/ps1 here;
#        2. upload everything to a DRAFT GitHub release agent-v<version>
#           (not public, not Latest) and check it;
#        3. deploy the hub; it renders its own setup scripts and refuses to
#           publish unless they match (daybreak P2-F);
#        4. only then make the GitHub release public and Latest.
#      A failure before 4 leaves a draft nobody can see; nothing public
#      points at artifacts the hub does not have. Needs gh authenticated
#      for Yan-Yu-Lin/reach.
# REACH_RESUME_AGENT_RELEASE=1 (with REACH_PUBLISH_AGENT_RELEASE=1 and the
#   same REACH_AGENT_VERSION) - finish a publish that stopped half-way: the
#   artifacts are taken from the existing draft (never rebuilt), verified
#   against the signed manifest, the deployed commit and a fresh render;
#   the hub step is skipped if the hub already serves this version; then
#   the release is promoted. Content that does not match is never replaced.
# REACH_PUBLIC_API_URL (default https://tunnels.arthurlin.dev) - API URL baked
#   into the rendered setup scripts; must equal default_hub.api_url on the hub.

cd "$(dirname "$0")/.."

SOURCE_ROOT="$PWD"
export CGO_ENABLED=0
DEPLOY_HOST="${REACH_DEPLOY_HOST:-reach-hub}"

require_clean_product_tree() {
  local status
  status="$(git -C "$SOURCE_ROOT" status --porcelain --untracked-files=normal)"
  status="$(printf '%s\n' "$status" | grep -v '^?? \.claude/$' || true)"
  if [ -n "$status" ]; then
    echo "[mac] ERROR: product tree has tracked or nonignored untracked changes" >&2
    printf '%s\n' "$status" >&2
    exit 1
  fi
}

require_clean_product_tree
# Release gate (daybreak round 6 R6-P1-01): deploy only from the one release
# branch, and only its exact pushed tip -- not an older commit of it. The hub
# checks the same thing again after fetching. No override exists.
# shellcheck source=release-gate.sh
. scripts/release-gate.sh
DEPLOY_BRANCH="$(git symbolic-ref --quiet --short HEAD)" || {
  echo "[mac] ERROR: deploy-from-mac requires the ${REACH_RELEASE_BRANCH} branch, not detached HEAD" >&2
  exit 1
}
if [ "$DEPLOY_BRANCH" != "$REACH_RELEASE_BRANCH" ]; then
  echo "[mac] ERROR: deploy only from ${REACH_RELEASE_BRANCH} (current: $DEPLOY_BRANCH)" >&2
  exit 1
fi
echo "[mac] fetching origin/${REACH_RELEASE_BRANCH} and verifying HEAD is its tip..."
require_release_head "[mac]" || exit 1
DEPLOY_COMMIT="$(git rev-parse HEAD)"

version_from_git() {
  local tag sha ts base
  if tag="$(git describe --tags --exact-match --match 'v[0-9]*' 2>/dev/null)"; then
    printf '%s\n' "${tag#v}"
    return 0
  fi
  sha="$(git rev-parse --short=12 HEAD)"
  ts="$(date -u +%Y%m%dT%H%M%SZ)"
  base="${REACH_VERSION_BASE:-0.1.0}"
  printf '%s-dev.%s.g%s\n' "$base" "$ts" "$sha"
}

build_agent() {
  local out="$1"
  local goos="$2"
  local arch="$3"
  local arm="${4:-}"
  echo "[mac] building reach-agent (${goos}/${arch}${arm:+ GOARM=$arm})..."
  if [ -n "$arm" ]; then
    GOTOOLCHAIN="$AGENT_GO_VERSION" GOOS="$goos" GOARCH="$arch" GOARM="$arm" CGO_ENABLED=0 go build -ldflags "${AGENT_LDFLAGS[*]}" -o "$out" ./cmd/reach-agent
  else
    GOTOOLCHAIN="$AGENT_GO_VERSION" GOOS="$goos" GOARCH="$arch" CGO_ENABLED=0 go build -ldflags "${AGENT_LDFLAGS[*]}" -o "$out" ./cmd/reach-agent
  fi
}

PUBLISH_AGENT_RELEASE="${REACH_PUBLISH_AGENT_RELEASE:-0}"
case "$PUBLISH_AGENT_RELEASE" in
  0|1) ;;
  *) echo "[mac] ERROR: REACH_PUBLISH_AGENT_RELEASE must be 0 or 1" >&2; exit 1 ;;
esac

AGENT_VERSION="${REACH_AGENT_VERSION:-$(version_from_git)}"
bash scripts/validate-release-version.sh "$AGENT_VERSION" || {
  echo "[mac] ERROR: invalid agent version" >&2
  exit 1
}
# One release sequence (Unix seconds) shared by the binaries and the signed
# manifest; agents seed their anti-rollback floor from the embedded value
# on first start (daybreak P2-1).
RELEASE_SEQUENCE="${REACH_RELEASE_SEQUENCE:-$(date -u +%s)}"
AGENT_LDFLAGS=("-X" "main.version=${AGENT_VERSION}" "-X" "main.releaseSequence=${RELEASE_SEQUENCE}")
RELEASE_KEY="${REACH_RELEASE_KEY:-$HOME/.minisign/reach-release.key}"
RELEASE_PASSWORD_FILE="${REACH_RELEASE_KEY_PASSWORD_FILE:-}"
if [ -z "$RELEASE_PASSWORD_FILE" ] && [ -f "$HOME/.minisign/reach-release.pass" ]; then
  RELEASE_PASSWORD_FILE="$HOME/.minisign/reach-release.pass"
fi

# Agents are built with one pinned Go toolchain (Stage 5). Go >= 1.24 needs
# Linux >= 3.2; the only 2.6.32 machine Reach ever had (islabx6, CentOS 6)
# is retiring, the oldest active Linux target is Ubuntu 18.04, and the
# published 8c74086 agent was already built with go1.26.1. GOTOOLCHAIN
# fetches this exact version if the local go differs; reach-release verify
# then checks every binary's recorded Go version.
AGENT_GO_VERSION="${REACH_AGENT_GO_VERSION:-go1.26.1}"
case "$AGENT_GO_VERSION" in go1.[0-9]*.[0-9]*) ;; *) echo "[mac] ERROR: REACH_AGENT_GO_VERSION must look like go1.N.M" >&2; exit 1 ;; esac

PUBLIC_API_URL="${REACH_PUBLIC_API_URL:-https://tunnels.arthurlin.dev}"
GITHUB_REPO="${REACH_GITHUB_REPO:-Yan-Yu-Lin/reach}"
RESUME_AGENT_RELEASE="${REACH_RESUME_AGENT_RELEASE:-0}"
case "$RESUME_AGENT_RELEASE" in 0|1) ;; *) echo "[mac] ERROR: REACH_RESUME_AGENT_RELEASE must be 0 or 1" >&2; exit 1 ;; esac
if [ "$RESUME_AGENT_RELEASE" = 1 ]; then
  [ "$PUBLISH_AGENT_RELEASE" = 1 ] || { echo "[mac] ERROR: REACH_RESUME_AGENT_RELEASE=1 needs REACH_PUBLISH_AGENT_RELEASE=1" >&2; exit 1; }
  [ -n "${REACH_AGENT_VERSION:-}" ] || { echo "[mac] ERROR: REACH_RESUME_AGENT_RELEASE=1 needs the REACH_AGENT_VERSION of the release to finish" >&2; exit 1; }
fi
RELEASE_TAG="agent-v${AGENT_VERSION}"
if [ "$PUBLISH_AGENT_RELEASE" = 1 ]; then
  command -v gh >/dev/null || { echo "[mac] ERROR: gh is required to publish the setup scripts on GitHub" >&2; exit 1; }
  if [ "$RESUME_AGENT_RELEASE" = 1 ]; then
    echo "[mac] resuming publication of reach-agent $AGENT_VERSION from GitHub release $RELEASE_TAG"
  else
    [ -f "$RELEASE_KEY" ] || { echo "[mac] ERROR: release signing key not found at $RELEASE_KEY" >&2; exit 1; }
    echo "[mac] agent version: $AGENT_VERSION (will be published)"
  fi
else
  echo "[mac] server-only deploy: no agent release is built or published (REACH_PUBLISH_AGENT_RELEASE=0)"
fi

RUN_ID="$(printf '%s' "$(date -u +%Y%m%dT%H%M%SZ)-$$-$RANDOM" | tr -cd 'A-Za-z0-9._-')"
BUILD_WORKTREE="$SOURCE_ROOT/.claude/worktrees/deploy-$RUN_ID"
git worktree add --detach "$BUILD_WORKTREE" "$DEPLOY_COMMIT" >/dev/null
cd "$BUILD_WORKTREE"
ARTIFACT_DIR="$(mktemp -d "${TMPDIR:-/tmp}/reach-agent-artifacts.XXXXXX")"
AGENT_TAR="${ARTIFACT_DIR}.tar.gz"
REMOTE_ARTIFACT_DIR=""
REMOTE_AGENT_TAR=""
cleanup() {
  trash "$ARTIFACT_DIR" "$AGENT_TAR" "$ARTIFACT_DIR.setup" 2>/dev/null || true
  git -C "$SOURCE_ROOT" worktree remove --force "$BUILD_WORKTREE" >/dev/null 2>&1 || true
  if [ -n "$REMOTE_ARTIFACT_DIR" ] && [ -n "$REMOTE_AGENT_TAR" ]; then
    ssh "$DEPLOY_HOST" "bash -s" -- "$REMOTE_ARTIFACT_DIR" "$REMOTE_AGENT_TAR" <<'REMOTE_CLEANUP' >/dev/null 2>&1 || true
set -u
artifact_dir="$1"
artifact_tar="$2"
case "$artifact_dir" in /tmp/reach-agent-artifacts.*) ;; *) exit 1 ;; esac
case "$artifact_tar" in /tmp/reach-agent-artifacts.*.tar.gz) ;; *) exit 1 ;; esac
if command -v trash >/dev/null 2>&1; then
  trash "$artifact_dir" "$artifact_tar" 2>/dev/null || true
else
  if [ -d "$artifact_dir" ]; then
    find "$artifact_dir" -depth -delete
  fi
  if [ -f "$artifact_tar" ]; then
    find "$artifact_tar" -delete
  fi
fi
REMOTE_CLEANUP
  fi
}
trap cleanup EXIT

DRAFT_READY=0
PROMOTED=0
resume_hint() {
  if [ "$DRAFT_READY" = 1 ] && [ "$PROMOTED" != 1 ]; then
    echo "[mac] GitHub release $RELEASE_TAG is still a DRAFT (not public). Finish it with:" >&2
    echo "  REACH_DEPLOY_HOST=$DEPLOY_HOST REACH_PUBLISH_AGENT_RELEASE=1 REACH_RESUME_AGENT_RELEASE=1 REACH_AGENT_VERSION=$AGENT_VERSION bash scripts/deploy-from-mac.sh" >&2
  fi
}
trap 'resume_hint; cleanup' EXIT

gh_release_state() { # prints none|draft|public
  local d
  if ! d="$(gh release view "$RELEASE_TAG" -R "$GITHUB_REPO" --json isDraft -q .isDraft 2>/dev/null)"; then
    echo none
  elif [ "$d" = true ]; then
    echo draft
  else
    echo public
  fi
}

# The dashboard shows the GitHub install line only if a public agent
# release ALREADY exists when this run starts (astra Stage 5 R-P1-A). What
# this run is about to promote does not count: the dashboard is built and
# installed on the hub before the promotion, and if the promotion fails a
# GitHub line would point at a Latest that does not exist. So the first
# publish keeps the hub's /setup.sh (same bytes, hash-checked), and the
# next deploy after a successful promotion switches the line.
DASHBOARD_SETUP_SH_URL=""
if command -v gh >/dev/null 2>&1; then
  # "gh release view" without a tag answers for the Latest published
  # release; drafts are never Latest.
  latest_tag="$(gh release view -R "$GITHUB_REPO" --json tagName -q .tagName 2>/dev/null || true)"
  latest_assets="$(gh release view -R "$GITHUB_REPO" --json assets -q '.assets[].name' 2>/dev/null || true)"
  case "$latest_tag" in
    agent-v*)
      if printf '%s\n' "$latest_assets" | grep -qx setup.sh; then
        DASHBOARD_SETUP_SH_URL="https://github.com/${GITHUB_REPO}/releases/latest/download/setup.sh"
      fi ;;
  esac
fi
echo "[mac] dashboard install line: ${DASHBOARD_SETUP_SH_URL:-hub /setup.sh (no public GitHub agent release yet)}"

HUB_DONE=0
if [ "$PUBLISH_AGENT_RELEASE" = 1 ] && [ "$RESUME_AGENT_RELEASE" = 1 ]; then
  state="$(gh_release_state)"
  [ "$state" != none ] || { echo "[mac] ERROR: GitHub release $RELEASE_TAG does not exist; nothing to resume" >&2; exit 1; }
  target="$(gh release view "$RELEASE_TAG" -R "$GITHUB_REPO" --json targetCommitish -q .targetCommitish)"
  [ "$target" = "$DEPLOY_COMMIT" ] || { echo "[mac] ERROR: $RELEASE_TAG targets $target, not the release tip $DEPLOY_COMMIT; refusing to resume" >&2; exit 1; }
  gh release download "$RELEASE_TAG" -R "$GITHUB_REPO" -D "$ARTIFACT_DIR" \
    -p 'reach-agent_*' -p checksums.txt -p manifest.json -p manifest.json.minisig
  mkdir -p "$ARTIFACT_DIR.published"
  gh release download "$RELEASE_TAG" -R "$GITHUB_REPO" -D "$ARTIFACT_DIR.published" -p setup.sh -p setup.ps1
  # Same checks as a fresh build: signature with the release key, every
  # binary's commit and Go version, the manifest's version and commit.
  uv run --script scripts/verify-release-artifacts.py --dir "$ARTIFACT_DIR" --version "$AGENT_VERSION" --commit "$DEPLOY_COMMIT"
  go run ./cmd/reach-release verify --manifest "$ARTIFACT_DIR/manifest.json" --artifacts-dir "$ARTIFACT_DIR" --go-version "$AGENT_GO_VERSION"
  SETUP_DIR="$ARTIFACT_DIR.setup"
  go run ./cmd/reach-release render-setup --manifest "$ARTIFACT_DIR/manifest.json" --api-url "$PUBLIC_API_URL" --out-dir "$SETUP_DIR"
  cmp -s "$SETUP_DIR/setup.sh" "$ARTIFACT_DIR.published/setup.sh" && cmp -s "$SETUP_DIR/setup.ps1" "$ARTIFACT_DIR.published/setup.ps1" || {
    echo "[mac] ERROR: the setup scripts on $RELEASE_TAG differ from a fresh render of its manifest; refusing to resume" >&2
    exit 1
  }
  SETUP_SH_SHA256="$(shasum -a 256 "$SETUP_DIR/setup.sh" | awk '{print $1}')"
  SETUP_PS1_SHA256="$(shasum -a 256 "$SETUP_DIR/setup.ps1" | awk '{print $1}')"
  hub_version="$(curl -fsS --max-time 20 "$PUBLIC_API_URL/downloads/reach-agent/latest.txt" 2>/dev/null | tr -d '\r\n' || true)"
  hub_setup="$(curl -fsS --max-time 20 "$PUBLIC_API_URL/setup.sh" 2>/dev/null | shasum -a 256 | awk '{print $1}' || true)"
  if [ "$hub_version" = "$AGENT_VERSION" ] && [ "$hub_setup" = "$SETUP_SH_SHA256" ]; then
    HUB_DONE=1
    echo "[mac] the hub already serves $AGENT_VERSION with these setup scripts; only the GitHub promotion is left"
  elif [ "$state" = public ]; then
    echo "[mac] ERROR: $RELEASE_TAG is already public but the hub does not serve it (latest=$hub_version); investigate by hand" >&2
    exit 1
  fi
  DRAFT_READY=1
  [ "$state" = draft ] || PROMOTED=1
  tar czf "$AGENT_TAR" -C "$ARTIFACT_DIR" .
elif [ "$PUBLISH_AGENT_RELEASE" = 1 ]; then
  if [ "$(gh_release_state)" != none ]; then
    echo "[mac] ERROR: GitHub release $RELEASE_TAG already exists; refusing to replace it (finish a half-done publish with REACH_RESUME_AGENT_RELEASE=1)" >&2
    exit 1
  fi
  build_agent "$ARTIFACT_DIR/reach-agent_linux_amd64" linux amd64
  build_agent "$ARTIFACT_DIR/reach-agent_linux_arm64" linux arm64
  build_agent "$ARTIFACT_DIR/reach-agent_linux_386" linux 386
  build_agent "$ARTIFACT_DIR/reach-agent_linux_armv6" linux arm 6
  build_agent "$ARTIFACT_DIR/reach-agent_linux_armv7" linux arm 7
  build_agent "$ARTIFACT_DIR/reach-agent_darwin_amd64" darwin amd64
  build_agent "$ARTIFACT_DIR/reach-agent_darwin_arm64" darwin arm64
  build_agent "$ARTIFACT_DIR/reach-agent_windows_amd64.exe" windows amd64
  build_agent "$ARTIFACT_DIR/reach-agent_windows_arm64.exe" windows arm64
  (
    cd "$ARTIFACT_DIR"
    shasum -a 256 reach-agent_* | awk '{print $1 "  " $2}' > checksums.txt
  )
  go run ./cmd/reach-release manifest --dir "$ARTIFACT_DIR" --version "$AGENT_VERSION" --commit "$DEPLOY_COMMIT" --sequence "$RELEASE_SEQUENCE"
  uv run --script scripts/verify-release-artifacts.py --dir "$ARTIFACT_DIR" --version "$AGENT_VERSION" --commit "$DEPLOY_COMMIT"
  SIGN_ARGS=(--key "$RELEASE_KEY")
  if [ -n "$RELEASE_PASSWORD_FILE" ]; then
    SIGN_ARGS+=(--password-file "$RELEASE_PASSWORD_FILE")
  fi
  go run ./cmd/reach-release sign "${SIGN_ARGS[@]}" --manifest "$ARTIFACT_DIR/manifest.json" --out "$ARTIFACT_DIR/manifest.json.minisig" --trusted-comment "reach-agent version=$AGENT_VERSION commit=$DEPLOY_COMMIT"
  go run ./cmd/reach-release verify --manifest "$ARTIFACT_DIR/manifest.json" --artifacts-dir "$ARTIFACT_DIR" --go-version "$AGENT_GO_VERSION"

  SETUP_DIR="$ARTIFACT_DIR.setup"
  go run ./cmd/reach-release render-setup --manifest "$ARTIFACT_DIR/manifest.json" --api-url "$PUBLIC_API_URL" --out-dir "$SETUP_DIR"
  SETUP_SH_SHA256="$(shasum -a 256 "$SETUP_DIR/setup.sh" | awk '{print $1}')"
  SETUP_PS1_SHA256="$(shasum -a 256 "$SETUP_DIR/setup.ps1" | awk '{print $1}')"

  tar czf "$AGENT_TAR" -C "$ARTIFACT_DIR" .

  # Step 2: a draft release -- not public, not Latest -- with everything a
  # resume needs, then check what GitHub stored.
  echo "[mac] uploading reach-agent ${AGENT_VERSION} to DRAFT GitHub release ${RELEASE_TAG}..."
  gh release create "$RELEASE_TAG" -R "$GITHUB_REPO" --draft --latest=false --target "$DEPLOY_COMMIT" \
    --title "reach-agent ${AGENT_VERSION}" \
    --notes "Setup scripts for reach-agent ${AGENT_VERSION} (commit ${DEPLOY_COMMIT}). setup.sh sha256 ${SETUP_SH_SHA256}; setup.ps1 sha256 ${SETUP_PS1_SHA256}. setup.sh downloads the agent from ${PUBLIC_API_URL} and verifies it with the release key embedded in it." \
    "$SETUP_DIR/setup.sh" "$SETUP_DIR/setup.ps1" "$ARTIFACT_DIR/manifest.json" "$ARTIFACT_DIR/manifest.json.minisig" \
    "$ARTIFACT_DIR/checksums.txt" "$ARTIFACT_DIR"/reach-agent_*
  DRAFT_READY=1
  [ "$(gh_release_state)" = draft ] || { echo "[mac] ERROR: $RELEASE_TAG is not a draft after creation" >&2; exit 1; }
  gh_sh="$(gh release download "$RELEASE_TAG" -R "$GITHUB_REPO" -p setup.sh -O - | shasum -a 256 | awk '{print $1}')"
  [ "$gh_sh" = "$SETUP_SH_SHA256" ] || { echo "[mac] ERROR: the draft holds a different setup.sh than was rendered" >&2; exit 1; }
fi

if [ "$PUBLISH_AGENT_RELEASE" = 1 ] && [ "$HUB_DONE" != 1 ]; then
  require_clean_product_tree
  test "$(git -C "$SOURCE_ROOT" rev-parse HEAD)" = "$DEPLOY_COMMIT" || {
    echo "[mac] ERROR: source HEAD changed while building artifacts" >&2
    exit 1
  }
  REMOTE_PATHS="$(ssh "$DEPLOY_HOST" 'artifact_dir=$(mktemp -d /tmp/reach-agent-artifacts.XXXXXX); artifact_tar="${artifact_dir}.tar.gz"; : > "$artifact_tar"; printf "%s\n%s\n" "$artifact_dir" "$artifact_tar"')"
  REMOTE_ARTIFACT_DIR="${REMOTE_PATHS%%$'\n'*}"
  REMOTE_AGENT_TAR="$(printf '%s\n' "$REMOTE_PATHS" | tail -n 1 | tr -d '\r\n')"
  case "$REMOTE_ARTIFACT_DIR" in /tmp/reach-agent-artifacts.*) ;; *) echo "[mac] ERROR: unsafe remote artifact directory" >&2; exit 1 ;; esac
  case "$REMOTE_AGENT_TAR" in /tmp/reach-agent-artifacts.*.tar.gz) ;; *) echo "[mac] ERROR: unsafe remote artifact tar" >&2; exit 1 ;; esac

  echo "[mac] uploading signed agent artifacts to ${DEPLOY_HOST}..."
  scp "$AGENT_TAR" "${DEPLOY_HOST}:${REMOTE_AGENT_TAR}"
else
  require_clean_product_tree
fi

# Do not trust whatever deploy script the hub happened to have before this run.
# The remote bootstrap first fetches and checks out the exact pushed commit, then
# runs that commit's deployment script. No source files are copied from the Mac.
INSTALL_REACHD_UNIT="${REACH_INSTALL_REACHD_UNIT:-0}"
case "$INSTALL_REACHD_UNIT" in 0|1) ;; *) echo "[mac] ERROR: REACH_INSTALL_REACHD_UNIT must be 0 or 1" >&2; exit 1 ;; esac
# DASHBOARD_SETUP_SH_URL was decided at the start from what is public now.
case "$DASHBOARD_SETUP_SH_URL" in ''|https://github.com/*/releases/latest/download/setup.sh) ;; *) echo "[mac] ERROR: bad dashboard setup URL" >&2; exit 1 ;; esac
deploy_hub() {
ssh "${DEPLOY_HOST}" "bash -s" -- "$DEPLOY_COMMIT" "$REACH_RELEASE_BRANCH" "${REMOTE_ARTIFACT_DIR:--}" "${REMOTE_AGENT_TAR:--}" "$AGENT_VERSION" "$INSTALL_REACHD_UNIT" "$PUBLISH_AGENT_RELEASE" "${SETUP_SH_SHA256:--}" "${SETUP_PS1_SHA256:--}" "${DASHBOARD_SETUP_SH_URL:--}" <<'REMOTE_DEPLOY'
set -Eeuo pipefail
deploy_commit="$1"
release_branch="$2"
artifact_dir="$3"
artifact_tar="$4"
agent_version="$5"
install_reachd_unit="$6"
publish_agent_release="$7"
setup_sh_sha256="$8"
setup_ps1_sha256="$9"
dashboard_setup_sh_url="${10}"
[ "$dashboard_setup_sh_url" != - ] || dashboard_setup_sh_url=""
case "$setup_sh_sha256$setup_ps1_sha256" in *[!0-9a-f-]*) echo "[mac] ERROR: bad setup script hash" >&2; exit 1 ;; esac
case "$release_branch" in release/*) ;; *) echo "[mac] ERROR: bad release branch" >&2; exit 1 ;; esac
case "$publish_agent_release" in 0|1) ;; *) echo "[mac] ERROR: bad publish flag" >&2; exit 1 ;; esac
cleanup_remote() {
  [ "$publish_agent_release" = 1 ] || return 0
  case "$artifact_dir" in /tmp/reach-agent-artifacts.*) ;; *) return 1 ;; esac
  case "$artifact_tar" in /tmp/reach-agent-artifacts.*.tar.gz) ;; *) return 1 ;; esac
  if command -v trash >/dev/null 2>&1; then
    trash "$artifact_dir" "$artifact_tar" 2>/dev/null || true
  else
    if [ -d "$artifact_dir" ]; then find "$artifact_dir" -depth -delete; fi
    if [ -f "$artifact_tar" ]; then find "$artifact_tar" -delete; fi
  fi
}
trap cleanup_remote EXIT
cd "$HOME"
command -v flock >/dev/null || { echo "[mac] ERROR: flock is required on hub" >&2; exit 1; }
# Safe deploy lock (daybreak round 5 N7): the lock directory must be a real
# directory owned by us and not group/other writable, and the lock file a
# regular file (not a symlink); it is opened without truncation, so a
# planted symlink can neither redirect the lock nor clobber a file.
open_deploy_lock() {
  local dir="$1" f="$1/deploy.lock" owner mode
  mkdir -p -m 0700 "$dir"
  owner="$(stat -c %u "$dir" 2>/dev/null || stat -f %u "$dir")"
  mode="$(stat -c %a "$dir" 2>/dev/null || stat -f %Lp "$dir")"
  if [ -L "$dir" ] || [ ! -d "$dir" ] || [ "$owner" != "$(id -u)" ]; then
    echo "ERROR: deploy lock directory $dir is not a private directory of ours" >&2; return 1
  fi
  if [ $(( 8#$mode & 8#022 )) -ne 0 ]; then
    echo "ERROR: deploy lock directory $dir is group/other writable" >&2; return 1
  fi
  if [ -L "$f" ] || { [ -e "$f" ] && [ ! -f "$f" ]; }; then
    echo "ERROR: deploy lock $f is not a regular file" >&2; return 1
  fi
  exec 9<>"$f"
}
lock_dir="${XDG_RUNTIME_DIR:-$HOME/.cache/reach}/reach"
open_deploy_lock "$lock_dir" || exit 1
if ! flock -n 9; then
  echo "[mac] ERROR: another Reach deployment is running" >&2
  exit 1
fi
if [ ! -d "$HOME/reach/.git" ]; then
  command -v gh >/dev/null || { echo "[mac] ERROR: hub clone missing at ~/reach and gh is unavailable" >&2; exit 1; }
  gh repo clone Yan-Yu-Lin/reach "$HOME/reach"
fi
cd "$HOME/reach"
status="$(git status --porcelain --untracked-files=normal)"
status="$(printf '%s\n' "$status" | grep -v '^?? \.claude/$' || true)"
if [ -n "$status" ]; then
  echo "[mac] ERROR: hub product tree has tracked or nonignored untracked changes" >&2
  printf '%s\n' "$status" >&2
  exit 1
fi
# Fetch exactly the release branch and require its tip to be the commit the
# Mac verified (an older commit of the branch is refused).
git fetch --quiet --no-tags origin "+refs/heads/${release_branch}:refs/remotes/origin/${release_branch}"
release_tip="$(git rev-parse --verify --quiet "refs/remotes/origin/${release_branch}^{commit}")" || {
  echo "[mac] ERROR: origin/${release_branch} is unavailable on hub" >&2
  exit 1
}
if [ "$release_tip" != "$deploy_commit" ]; then
  echo "[mac] ERROR: hub sees origin/${release_branch} at ${release_tip}, not ${deploy_commit}" >&2
  exit 1
fi
git checkout --detach "$deploy_commit"
test "$(git rev-parse HEAD)" = "$deploy_commit"
if [ "$publish_agent_release" = 1 ]; then
  mkdir -p "$artifact_dir"
  tar xzf "$artifact_tar" -C "$artifact_dir"
  REACH_DEPLOY_COMMIT="$deploy_commit" \
  REACH_PUBLISH_AGENT_RELEASE=1 \
  REACH_AGENT_VERSION="$agent_version" \
  REACH_AGENT_ARTIFACT_DIR="$artifact_dir" \
  REACH_EXPECTED_SETUP_SHA256="$setup_sh_sha256" \
  REACH_EXPECTED_SETUP_PS1_SHA256="$setup_ps1_sha256" \
  REACH_DEPLOY_LOCK_HELD=1 \
  NUXT_PUBLIC_SETUP_SH_URL="$dashboard_setup_sh_url" \
  REACH_INSTALL_REACHD_UNIT="$install_reachd_unit" \
  CGO_ENABLED=0 \
  bash scripts/deploy-jason.sh 9>&9
else
  REACH_DEPLOY_COMMIT="$deploy_commit" \
  REACH_PUBLISH_AGENT_RELEASE=0 \
  REACH_DEPLOY_LOCK_HELD=1 \
  NUXT_PUBLIC_SETUP_SH_URL="$dashboard_setup_sh_url" \
  REACH_INSTALL_REACHD_UNIT="$install_reachd_unit" \
  CGO_ENABLED=0 \
  bash scripts/deploy-jason.sh 9>&9
fi
REMOTE_DEPLOY
}
if [ "$HUB_DONE" = 1 ]; then
  echo "[mac] skipping the hub deploy (already done)"
else
  deploy_hub
fi

# Step 4: the hub serves this version; now make the installer public.
if [ "$PUBLISH_AGENT_RELEASE" = 1 ] && [ "$PROMOTED" != 1 ]; then
  echo "[mac] making GitHub release ${RELEASE_TAG} public and Latest..."
  gh release edit "$RELEASE_TAG" -R "$GITHUB_REPO" --draft=false --latest
  [ "$(gh_release_state)" = public ] || { echo "[mac] ERROR: $RELEASE_TAG is still not public" >&2; exit 1; }
  PROMOTED=1
fi

if [ "$PUBLISH_AGENT_RELEASE" = 1 ]; then
  echo "[mac] done. Published reach-agent v${AGENT_VERSION}."
  if [ -z "$DASHBOARD_SETUP_SH_URL" ]; then
    echo "[mac] the dashboard still shows the hub's /setup.sh (this was the first public agent release)."
    echo "[mac] switch it to the GitHub line with a server-only deploy: REACH_DEPLOY_HOST=$DEPLOY_HOST bash scripts/deploy-from-mac.sh"
  fi
  echo "[mac] install line (independent origin):"
  echo "  curl -fsSL https://github.com/${GITHUB_REPO}/releases/download/agent-v${AGENT_VERSION}/setup.sh | bash -s -- --name NAME --token '<code>' --yes"
else
  echo "[mac] done. Server-only deploy; agent release unchanged."
fi
