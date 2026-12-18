#!/usr/bin/env bash
# Regressions for the deploy entry points:
# - daybreak round 4 P1-01: a Stage 4 (server-only) deploy must not build,
#   sign, upload or publish an agent release.
# - daybreak round 6 R6-P1-01: only the exact pushed tip of the one release
#   branch deploys -- on the Mac, again on the hub, and when deploy-jason.sh
#   is run directly. No override, no detached-HEAD switch to main.
#
# Runs the working-tree scripts from a throwaway clone whose branch has the
# real release branch name (the scripts have no test override). ssh/scp/go/uv
# are stand-ins; the remote deploy script that deploy-from-mac.sh sends over
# ssh really runs, in a fake hub home, up to the point where it starts
# scripts/deploy-jason.sh, which is replaced by a recorder of its environment.
#
# Usage (from the repo root): bash scripts/test-deploy-from-mac.sh
set -Eeuo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d /tmp/reach-dfm-test.XXXXXX)"
trap 'trash "$work" /tmp/reach-agent-artifacts.test$$* 2>/dev/null || true' EXIT

release="$(sed -n 's/^REACH_RELEASE_BRANCH="\(.*\)"$/\1/p' "$repo/scripts/release-gate.sh")"
[ -n "$release" ] || { echo "FAIL: cannot read the release branch name"; exit 1; }

git init -q --bare "$work/origin.git"
git clone -q "$repo" "$work/src"
git -C "$work/src" remote set-url origin "$work/origin.git"
gitc() { git -C "$work/src" -c user.name=test -c user.email=test@invalid "$@"; }
gitc checkout -q -B "$release"
for f in deploy-from-mac.sh deploy-jason.sh release-gate.sh; do
  cp "$repo/scripts/$f" "$work/src/scripts/$f"
done
gitc add scripts
gitc commit -qm "test copy" --allow-empty
gitc push -q origin "$release"

hub="$work/hub"
mkdir -p "$hub" "$work/run"
git clone -q "$work/origin.git" "$hub/reach"
git clone -q -b "$release" "$work/origin.git" "$work/mover"
log="$work/calls"
bin="$work/bin"
mkdir -p "$bin"
export TEST_WORK="$work" TEST_PID=$$

cat > "$work/fake-deploy-jason.sh" <<'EOF'
#!/bin/bash
env | grep -E '^(REACH_(PUBLISH_AGENT_RELEASE|AGENT_ARTIFACT_DIR|AGENT_VERSION|EXPECTED_SETUP_SHA256|EXPECTED_SETUP_PS1_SHA256)|NUXT_PUBLIC_SETUP_SH_URL)=' | sort > "$TEST_WORK/remote-env"
echo "deploy-jason" >> "$TEST_WORK/calls"
# TEST_HUB_FAIL=1: the hub deploy fails (e.g. the setup hash gate).
[ "${TEST_HUB_FAIL:-0}" != 1 ] || exit 9
# A successful publish leaves the hub serving this version.
if [ "${REACH_PUBLISH_AGENT_RELEASE:-0}" = 1 ]; then
  printf '%s\n' "$REACH_AGENT_VERSION" > "$TEST_WORK/hub-latest.txt"
  printf 'rendered sh\n' > "$TEST_WORK/hub-setup.sh"
fi
EOF

# TEST_MOVE_TIP=1: someone pushes to the release branch after the Mac checked
# it and before the hub fetches.
cat > "$bin/ssh" <<'EOF'
#!/bin/bash
echo "ssh $*" >> "$TEST_WORK/calls"
if [ "$2" = "bash -s" ]; then
  shift 3
  body="$(cat)"
  if [ "${TEST_MOVE_TIP:-0}" = 1 ]; then
    git -C "$TEST_WORK/mover" -c user.name=t -c user.email=t@invalid commit -qm moved --allow-empty
    git -C "$TEST_WORK/mover" push -q origin HEAD
  fi
  case "$body" in
    *scripts/deploy-jason.sh*)
      body="${body//bash scripts\/deploy-jason.sh/bash $TEST_WORK\/fake-deploy-jason.sh}"
      HOME="$TEST_WORK/hub" XDG_RUNTIME_DIR="$TEST_WORK/run" bash -c "$body" remote "$@"
      exit $? ;;
  esac
  exit 0
fi
d="/tmp/reach-agent-artifacts.test$TEST_PID"; tar czf "$d.tar.gz" -T /dev/null; printf '%s\n%s\n' "$d" "$d.tar.gz"
EOF
printf '#!/bin/bash\necho "uv $*" >> "$TEST_WORK/calls"\n' > "$bin/uv"
# scp: TEST_SCP_FAIL=1 simulates a failed upload (astra's fault injection).
cat > "$bin/scp" <<'EOF2'
#!/bin/bash
echo "scp $*" >> "$TEST_WORK/calls"
[ "${TEST_SCP_FAIL:-0}" != 1 ] || exit 7
EOF2
# curl: the resume path asks the public hub what it serves.
cat > "$bin/curl" <<'EOF2'
#!/bin/bash
echo "curl $*" >> "$TEST_WORK/calls"
for a in "$@"; do url="$a"; done
case "$url" in
  */downloads/reach-agent/latest.txt) cat "$TEST_WORK/hub-latest.txt" 2>/dev/null ;;
  */setup.sh) cat "$TEST_WORK/hub-setup.sh" 2>/dev/null ;;
  *) exit 22 ;;
esac
EOF2
# go: records the call; render-setup writes two small scripts.
cat > "$bin/go" <<'EOF2'
#!/bin/bash
echo "go $*" >> "$TEST_WORK/calls"
if [ "$1" = build ]; then
  prev=""; for a in "$@"; do [ "$prev" = -o ] && : > "$a"; prev="$a"; done
fi
if [ "$2" = ./cmd/reach-release ] && [ "$3" = manifest ]; then
  prev=""; for a in "$@"; do [ "$prev" = --dir ] && echo '{"manifest":1}' > "$a/manifest.json"; prev="$a"; done
fi
if [ "$2" = ./cmd/reach-release ] && [ "$3" = sign ]; then
  prev=""; for a in "$@"; do [ "$prev" = --out ] && echo sig > "$a"; prev="$a"; done
fi
if [ "$2" = ./cmd/reach-release ] && [ "$3" = render-setup ]; then
  prev=""; for a in "$@"; do [ "$prev" = --out-dir ] && out="$a"; prev="$a"; done
  mkdir -p "$out"; echo "rendered sh" > "$out/setup.sh"; echo "rendered ps1" > "$out/setup.ps1"
fi
EOF2
# gh: a stateful stand-in for GitHub releases in $TEST_WORK/gh/<tag>/
# (state: draft|public; target: commit; assets/). "release view" with no tag
# answers for the Latest public release. TEST_GH_EDIT_FAIL=1 makes the
# promotion fail; TEST_GH_TAMPER=1 changes setup.sh on the stored release.
cat > "$bin/gh" <<'EOF2'
#!/bin/bash
echo "gh $*" >> "$TEST_WORK/calls"
g="$TEST_WORK/gh"; mkdir -p "$g"
[ "$1" = release ] || exit 0
cmd="$2"; shift 2
tag=""; [ $# -gt 0 ] && case "$1" in -*) ;; *) tag="$1"; shift ;; esac
draft=0; latest=""; target=""; q=""; out=""; dir=""; pats=(); files=()
while [ $# -gt 0 ]; do
  case "$1" in
    -R|--title|--notes) shift 2 ;;
    --draft) draft=1; shift ;;
    --draft=false) draft=f; shift ;;
    --latest) latest=1; shift ;;
    --latest=false) latest=0; shift ;;
    --target) target="$2"; shift 2 ;;
    --json) shift 2 ;;
    -q) q="$2"; shift 2 ;;
    -O) out="$2"; shift 2 ;;
    -D) dir="$2"; shift 2 ;;
    -p) pats+=("$2"); shift 2 ;;
    *) files+=("$1"); shift ;;
  esac
done
case "$cmd" in
  view)
    if [ -z "$tag" ]; then tag="$(cat "$g/LATEST" 2>/dev/null)"; [ -n "$tag" ] || exit 1; fi
    [ -d "$g/$tag" ] || exit 1
    case "$q" in
      .isDraft) [ "$(cat "$g/$tag/state")" = draft ] && echo true || echo false ;;
      .tagName) echo "$tag" ;;
      .targetCommitish) cat "$g/$tag/target" ;;
      '.assets[].name') ls "$g/$tag/assets" ;;
    esac ;;
  create)
    [ ! -d "$g/$tag" ] || exit 1
    mkdir -p "$g/$tag/assets"; echo "$target" > "$g/$tag/target"
    if [ "$draft" = 1 ]; then echo draft > "$g/$tag/state"; else echo public > "$g/$tag/state"; [ "$latest" = 0 ] || echo "$tag" > "$g/LATEST"; fi
    for f in "${files[@]}"; do cp "$f" "$g/$tag/assets/"; done
    [ "${TEST_GH_TAMPER:-0}" != 1 ] || echo tampered > "$g/$tag/assets/setup.sh" ;;
  edit)
    [ "${TEST_GH_EDIT_FAIL:-0}" != 1 ] || exit 1
    [ -d "$g/$tag" ] || exit 1
    [ "$draft" = f ] && echo public > "$g/$tag/state"
    [ "$latest" = 1 ] && echo "$tag" > "$g/LATEST" ;;
  download)
    [ -d "$g/$tag" ] || exit 1
    for p in "${pats[@]}"; do
      for f in "$g/$tag/assets/"$p; do
        [ -e "$f" ] || continue
        if [ "$out" = - ]; then cat "$f"; else mkdir -p "$dir"; cp "$f" "$dir/"; fi
      done
    done ;;
esac
exit 0
EOF2
printf '#!/bin/bash\nexit 0\n' > "$bin/trash"
command -v flock >/dev/null || printf '#!/bin/bash\nexit 0\n' > "$bin/flock"
chmod +x "$bin"/*

run() { # publish-flag ("" = unset)
  : > "$log"; : > "$work/remote-env"
  if [ -z "${TEST_KEEP_STATE:-}" ]; then
    for f in "$work/gh" "$work/hub-latest.txt" "$work/hub-setup.sh"; do
      [ ! -e "$f" ] || trash "$f"
    done
  fi
  (
    cd "$work/src"
    export PATH="$bin:$PATH" REACH_DEPLOY_HOST=fake-hub HOME="$work/home"
    mkdir -p "$HOME"
    if [ -n "$1" ]; then export REACH_PUBLISH_AGENT_RELEASE="$1"; else unset REACH_PUBLISH_AGENT_RELEASE; fi
    bash scripts/deploy-from-mac.sh
  ) > "$work/out" 2>&1
}

fail() { echo "FAIL: $*"; sed 's/^/  /' "$log"; sed 's/^/  > /' "$work/out"; exit 1; }

for flag in "" 0; do
  run "$flag" || fail "deploy-from-mac.sh (flag='$flag') failed"
  if grep -q '^go ' "$log"; then fail "flag='$flag': agent built/signed (go was called)"; fi
  if grep -q '^scp ' "$log"; then fail "flag='$flag': artifacts uploaded"; fi
  grep -qx 'REACH_PUBLISH_AGENT_RELEASE=0' "$work/remote-env" || fail "flag='$flag': deploy-jason.sh not started with publish=0"
  if grep -q 'REACH_AGENT_ARTIFACT_DIR' "$work/remote-env"; then fail "flag='$flag': deploy-jason.sh given an artifact dir"; fi
  grep -q 'Server-only deploy' "$work/out" || fail "flag='$flag': no server-only message"
  [ "$(git -C "$hub/reach" rev-parse HEAD)" = "$(git -C "$work/src" rev-parse HEAD)" ] || fail "hub not at the release tip"
  echo "ok: REACH_PUBLISH_AGENT_RELEASE='${flag:-unset}' builds and publishes no agent"
done

if run 2; then fail "REACH_PUBLISH_AGENT_RELEASE=2 accepted"; fi
if grep -q 'bash -s' "$log"; then fail "invalid flag still reached the hub"; fi
echo "ok: invalid REACH_PUBLISH_AGENT_RELEASE refused"

if run 1; then fail "publish without a signing key succeeded"; fi
grep -q 'release signing key not found' "$work/out" || fail "publish=1 did not check the key"
if grep -q 'bash -s' "$log"; then fail "publish=1 without key reached the hub"; fi
echo "ok: REACH_PUBLISH_AGENT_RELEASE=1 still requires the signing key"

# Stage 5 publish (astra P1-01): draft GitHub release first, then the hub,
# then promotion to public Latest.
mkdir -p "$work/home/.minisign"
: > "$work/home/.minisign/reach-release.key"
export REACH_AGENT_VERSION=9.0.0-test
tag=agent-v9.0.0-test
line_of() { grep -n -- "$1" "$log" | head -1 | cut -d: -f1; }

run 1 || fail "publish=1 with a key failed"
create_line="$(line_of "^gh release create $tag")"
scp_line="$(line_of '^scp ')"
hub_line="$(line_of '^deploy-jason')"
edit_line="$(line_of "^gh release edit $tag")"
[ -n "$create_line" ] && [ -n "$edit_line" ] || fail "no draft create or promotion"
grep -q -- "^gh release create $tag .*--draft --latest=false" "$log" || fail "release not created as a non-Latest draft"
[ "$create_line" -lt "$scp_line" ] && [ "$scp_line" -lt "$hub_line" ] && [ "$hub_line" -lt "$edit_line" ] || fail "order is not draft -> upload -> hub -> promote"
grep -q -- "^gh release edit $tag .*--draft=false --latest" "$log" || fail "promotion does not make it public Latest"
[ "$(cat "$work/gh/$tag/state")" = public ] && [ "$(cat "$work/gh/LATEST")" = "$tag" ] || fail "release not public/Latest at the end"
for a in setup.sh setup.ps1 manifest.json manifest.json.minisig checksums.txt reach-agent_linux_arm64; do
  [ -e "$work/gh/$tag/assets/$a" ] || fail "draft lacks $a (a resume needs it)"
done
for a in reach-agent_windows_amd64.exe reach-agent_windows_arm64.exe; do
  [ -e "$work/gh/$tag/assets/$a" ] || fail "draft lacks $a (Windows enrollment needs it)"
done
grep -q -- '--go-version go1.26.1' "$log" || fail "release binaries not checked for the pinned Go version"
want_sh="$(printf 'rendered sh\n' | shasum -a 256 | awk '{print $1}')"
grep -qx "REACH_EXPECTED_SETUP_SHA256=$want_sh" "$work/remote-env" || fail "hub not given the rendered setup.sh hash"
grep -qx 'REACH_PUBLISH_AGENT_RELEASE=1' "$work/remote-env" || fail "deploy-jason.sh not started with publish=1"
if grep -q 'NUXT_PUBLIC_SETUP_SH_URL=https' "$work/remote-env"; then fail "first publish built the dashboard with a GitHub line before any release was public"; fi
grep -q 'switch it to the GitHub line with a server-only deploy' "$work/out" || fail "first publish did not say how to switch the dashboard"
echo "ok: publish goes draft -> upload -> hub -> public Latest"

# astra's fault injection: the upload fails. Nothing public may exist.
if TEST_SCP_FAIL=1 run 1; then fail "failed upload reported success"; fi
[ "$(cat "$work/gh/$tag/state")" = draft ] || fail "release public after a failed upload"
[ ! -e "$work/gh/LATEST" ] || fail "a Latest release exists after a failed upload"
if grep -q '^deploy-jason' "$log"; then fail "hub deployed after a failed upload"; fi
grep -q 'REACH_RESUME_AGENT_RELEASE=1' "$work/out" || fail "no resume instruction printed"
echo "ok: failed upload leaves only a draft and prints how to resume"
# A plain retry of the same version is refused; a resume finishes it from
# the draft without rebuilding.
if TEST_KEEP_STATE=1 run 1; then fail "retry replaced an existing release"; fi
grep -q 'already exists' "$work/out" || fail "existing release not explained"
TEST_KEEP_STATE=1 REACH_RESUME_AGENT_RELEASE=1 run 1 || fail "resume after a failed upload failed"
if grep -q '^go build' "$log"; then fail "resume rebuilt the agent"; fi
if grep -q '^gh release create' "$log"; then fail "resume created another release"; fi
[ -n "$(line_of '^scp ')" ] && [ -n "$(line_of '^deploy-jason')" ] || fail "resume did not deploy the hub"
[ "$(line_of '^deploy-jason')" -lt "$(line_of "^gh release edit $tag")" ] || fail "resume promoted before the hub"
[ "$(cat "$work/gh/$tag/state")" = public ] || fail "resume did not promote"
echo "ok: resume after a failed upload deploys from the draft, then promotes"

# The hub deploy fails (e.g. hash gate): still only a draft.
if TEST_HUB_FAIL=1 run 1; then fail "failed hub deploy reported success"; fi
[ "$(cat "$work/gh/$tag/state")" = draft ] || fail "release public after a failed hub deploy"
[ ! -e "$work/gh/LATEST" ] || fail "a Latest release exists after a failed hub deploy"
echo "ok: failed hub deploy leaves only a draft"

# The hub succeeded but the promotion failed: resume only promotes.
# astra R-P1-A: on this first publish the dashboard already installed on
# the hub must not point at GitHub, where nothing is public.
if TEST_GH_EDIT_FAIL=1 run 1; then fail "failed promotion reported success"; fi
[ "$(cat "$work/gh/$tag/state")" = draft ] || fail "state after failed promotion"
[ ! -e "$work/gh/LATEST" ] || fail "a Latest exists after a failed first promotion"
grep -q '^NUXT_PUBLIC_SETUP_SH_URL' "$work/remote-env" || fail "hub deploy did not record the dashboard setting"
if grep -q 'NUXT_PUBLIC_SETUP_SH_URL=https' "$work/remote-env"; then fail "dashboard points at GitHub after a failed first promotion"; fi
echo "ok: failed first promotion leaves the dashboard on the hub's /setup.sh"
TEST_KEEP_STATE=1 REACH_RESUME_AGENT_RELEASE=1 run 1 || fail "promotion-only resume failed"
if grep -q '^deploy-jason\|^scp ' "$log"; then fail "promotion-only resume touched the hub again"; fi
[ "$(cat "$work/gh/$tag/state")" = public ] || fail "promotion-only resume did not promote"
echo "ok: promotion-only resume does not touch the hub"

# A draft whose content does not match a fresh render is never used.
if TEST_GH_TAMPER=1 TEST_SCP_FAIL=1 run 1; then fail "tampered run succeeded"; fi
if TEST_KEEP_STATE=1 REACH_RESUME_AGENT_RELEASE=1 run 1; then fail "resume accepted a tampered draft"; fi
grep -q 'differ from a fresh render' "$work/out" || fail "tampered draft not explained"
if grep -q '^deploy-jason\|^gh release edit' "$log"; then fail "tampered draft reached the hub or was promoted"; fi
echo "ok: resume refuses a draft whose setup scripts differ"

# Resume with nothing to resume, or with a release made at another commit.
if REACH_RESUME_AGENT_RELEASE=1 run 1; then fail "resume without a release succeeded"; fi
grep -q 'nothing to resume' "$work/out" || fail "missing release not explained"
TEST_SCP_FAIL=1 run 1 || true
echo 0000000000000000000000000000000000000000 > "$work/gh/$tag/target"
if TEST_KEEP_STATE=1 REACH_RESUME_AGENT_RELEASE=1 run 1; then fail "resume accepted a release at another commit"; fi
grep -q 'refusing to resume' "$work/out" || fail "foreign-commit release not explained"
echo "ok: resume refuses a missing release or one made at another commit"

# First rollout: a server-only deploy before any public agent release keeps
# the dashboard on the hub's /setup.sh; once one is public it switches.
run 0 || fail "server-only deploy failed"
if grep -q 'github.com' "$work/remote-env"; then fail "dashboard pointed at GitHub before any public release"; fi
run 1 || fail "publish failed"
TEST_KEEP_STATE=1 run 0 || fail "server-only deploy after a publish failed"
grep -qx "NUXT_PUBLIC_SETUP_SH_URL=https://github.com/Yan-Yu-Lin/reach/releases/latest/download/setup.sh" "$work/remote-env" || fail "dashboard not on GitHub after a public release"
# A later publish while an older release is public keeps the GitHub line
# (Latest stays the older, working release if this promotion fails).
TEST_KEEP_STATE=1 REACH_AGENT_VERSION=9.0.1-test run 1 || fail "second publish failed"
grep -qx "NUXT_PUBLIC_SETUP_SH_URL=https://github.com/Yan-Yu-Lin/reach/releases/latest/download/setup.sh" "$work/remote-env" || fail "second publish dropped the GitHub line"
echo "ok: dashboard install line uses the hub until a public release exists"
unset REACH_AGENT_VERSION
trash "$work/home/.minisign"

# Only the release branch may deploy; REACH_ALLOW_BRANCH no longer exists.
gitc checkout -q -b some-feature
if REACH_ALLOW_BRANCH=some-feature run ""; then fail "deploy from a non-release branch accepted"; fi
grep -q "deploy only from $release" "$work/out" || fail "non-release branch not explained"
if grep -q 'bash -s' "$log"; then fail "non-release branch reached the hub"; fi
echo "ok: only $release deploys (REACH_ALLOW_BRANCH ignored)"

# Another branch under release/ is refused too.
gitc checkout -q -b release/other
if run ""; then fail "another release/* branch accepted"; fi
grep -q "deploy only from $release" "$work/out" || fail "release/other not explained"
echo "ok: other release/* branches refused"

# Detached HEAD is refused.
gitc checkout -q --detach "$release"
if run ""; then fail "detached HEAD accepted"; fi
grep -q 'not detached HEAD' "$work/out" || fail "detached HEAD not explained"
echo "ok: detached HEAD refused"

# An older commit of the release branch (an ancestor of the pushed tip) is refused.
gitc checkout -q "$release"
old="$(git -C "$work/src" rev-parse HEAD)"
gitc commit -qm "newer release commit" --allow-empty
gitc push -q origin "$release"
gitc reset -q --hard "$old"
if run ""; then fail "stale ancestor of the release tip accepted"; fi
grep -q 'is not the tip of origin' "$work/out" || fail "stale ancestor not explained"
if grep -q 'bash -s' "$log"; then fail "stale ancestor reached the hub"; fi
echo "ok: older release commit refused (exact tip required)"

# The hub re-checks: if the tip moves after the Mac check, the hub refuses
# the commit it was sent and never starts deploy-jason.sh.
gitc reset -q --hard "origin/$release"
git -C "$work/mover" pull -q --ff-only
if TEST_MOVE_TIP=1 run ""; then fail "hub accepted a commit that is no longer the release tip"; fi
grep -q 'hub sees origin/' "$work/out" || fail "hub tip check not explained"
[ ! -s "$work/remote-env" ] || fail "deploy-jason.sh started after the hub tip check failed"
echo "ok: the hub requires the exact release tip too"

# deploy-jason.sh run directly on the hub applies the same gate and never
# moves a detached HEAD to main.
direct() {
  (cd "$hub/reach" && PATH="$bin:$PATH" HOME="$hub" XDG_RUNTIME_DIR="$work/run" bash scripts/deploy-jason.sh) > "$work/out" 2>&1
}
git -C "$hub/reach" fetch -q origin
git -C "$hub/reach" checkout -q --detach "origin/$release~1"
before="$(git -C "$hub/reach" rev-parse HEAD)"
if direct; then fail "direct deploy-jason.sh accepted a stale release commit"; fi
grep -q 'is not the tip of origin' "$work/out" || fail "direct stale commit not explained"
[ "$(git -C "$hub/reach" rev-parse HEAD)" = "$before" ] || fail "direct deploy-jason.sh moved HEAD"
if git -C "$hub/reach" symbolic-ref -q HEAD >/dev/null; then fail "direct deploy-jason.sh switched to a branch"; fi
echo "ok: direct deploy-jason.sh refuses a stale commit and leaves a detached HEAD alone"

git -C "$hub/reach" checkout -q -b behind "origin/$release"
git -C "$work/mover" pull -q --ff-only
git -C "$work/mover" -c user.name=t -c user.email=t@invalid commit -qm "tip moves again" --allow-empty
git -C "$work/mover" push -q origin HEAD
if direct; then fail "direct deploy-jason.sh accepted a checkout behind the release tip"; fi
grep -q 'is not the tip of origin' "$work/out" || fail "direct behind-tip not explained"
echo "ok: direct deploy-jason.sh requires the exact release tip"

# The gate itself passes at the exact tip.
git -C "$hub/reach" checkout -q --detach "origin/$release"
(cd "$hub/reach" && . scripts/release-gate.sh && require_release_head "[t]") > "$work/out" 2>&1 || fail "gate refused the exact tip"
echo "ok: the gate accepts the exact tip"
echo "PASS: deploy-from-mac publication and release gate"
