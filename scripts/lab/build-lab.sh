#!/usr/bin/env bash
# Build everything the Stage 5 lab needs, from source copies in which the
# production release public key is replaced by a throwaway lab key. The
# production signing key never signs a lab build.
#
# Output: $1 (default /tmp/reach-lab-build) containing
#   lab.key / lab.pub              throwaway minisign key pair
#   reachd-old  reachd-new         linux/amd64 (old = 8c74086, production before Stage 4)
#   agent-old-<arch>               74b809c agent (what omarchy / ntut-vpn-help run)
#   agent-8c-<arch>                8c74086 agent (latest published)
#   rel/<version>/...              signed lab releases of the new agent:
#       v1   the branch head
#       v2   the branch head again (a normal update)
#       v3   never confirms (proveSSHPath always fails) -> must roll back
#   setup.sh setup.ps1             rendered for the lab API URL, v1
#
# Usage: bash scripts/lab/build-lab.sh [outdir]
set -Eeuo pipefail
repo="$(cd "$(dirname "$0")/../.." && pwd)"
out="${1:-/tmp/reach-lab-build}"
api="${REACH_LAB_API_URL:-http://127.0.0.1:8080}"
prodkey="RWQ+MT09E8yd1V1tf3J3NI3Eb7L9DgMgNrN4SiqdrTs1Y2C61++bpyYY"
mkdir -p "$out"
cd "$repo"
export CGO_ENABLED=0 GOFLAGS=-buildvcs=false

if [ ! -f "$out/lab.key" ]; then
  go run ./cmd/reach-release keygen --key "$out/lab.key" --pub "$out/lab.pub" --password-file "$out/lab.pass" >/dev/null
fi
labkey="$(tail -n 1 "$out/lab.pub")"

src() { # rev dir: exported tree with the lab key swapped in
  local rev="$1" dir="$2"
  [ -d "$dir" ] && trash "$dir"
  mkdir -p "$dir"
  if [ "$rev" = WORKTREE ]; then
    git ls-files -z | xargs -0 tar -cf - | tar -xf - -C "$dir"
  else
    git archive "$rev" | tar -x -C "$dir"
  fi
  grep -rl --null "$prodkey" "$dir" | xargs -0 sed -i '' "s|$prodkey|$labkey|g"
  ! grep -rq "$prodkey" "$dir"
}

src 8c74086 "$out/src-8c"
src 74b809c "$out/src-old"
src WORKTREE "$out/src-new"
# v3: a candidate that can never prove the SSH path, so it must roll back.
cp -R "$out/src-new" "$out/src-v3"
python3 - "$out/src-v3/cmd/reach-agent/update_confirm.go" <<'EOF'
import sys
p = sys.argv[1]; s = open(p).read()
a = "func (d *Daemon) proveSSHPath(ctx context.Context) error {\n"
assert a in s
s = s.replace(a, a + "\tif true {\n\t\treturn fmt.Errorf(\"lab v3: never confirms\")\n\t}\n", 1)
open(p, "w").write(s)
EOF

(cd "$out/src-8c" && GOOS=linux GOARCH=amd64 go build -o "$out/reachd-old" .)
(cd "$out/src-new" && GOOS=linux GOARCH=amd64 go build -o "$out/reachd-new" .)
for arch in amd64 arm64; do
  (cd "$out/src-old" && GOOS=linux GOARCH=$arch go build -ldflags "-X main.version=0.1.0-dev.20260703T232110Z.g74b809cc88f4" -o "$out/agent-old-$arch" ./cmd/reach-agent)
  (cd "$out/src-8c" && GOOS=linux GOARCH=$arch go build -ldflags "-X main.version=0.1.0-dev.20261104T195003Z.g8c74086afe9e" -o "$out/agent-8c-$arch" ./cmd/reach-agent)
done

base_seq="$(date -u +%s)"
release() { # name srcdir seq
  local v="0.3.0-lab.$1" dir="$out/rel/v0.3.0-lab.$1" s="$2" seq="$3"
  mkdir -p "$dir"
  for t in "linux amd64 reach-agent_linux_amd64" "linux arm64 reach-agent_linux_arm64" "linux 386 reach-agent_linux_386" \
           "linux arm reach-agent_linux_armv6 6" "linux arm reach-agent_linux_armv7 7" \
           "darwin amd64 reach-agent_darwin_amd64" "darwin arm64 reach-agent_darwin_arm64"; do
    read -r goos goarch name goarm <<<"$t"
    (cd "$s" && GOOS=$goos GOARCH=$goarch GOARM=$goarm go build -ldflags "-X main.version=$v -X main.releaseSequence=$seq" -o "$dir/$name" ./cmd/reach-agent)
  done
  (cd "$dir" && shasum -a 256 reach-agent_* | awk '{print $1 "  " $2}' > checksums.txt)
  (cd "$s" && go run ./cmd/reach-release manifest --dir "$dir" --version "$v" --commit lab --sequence "$seq" >/dev/null)
  (cd "$s" && go run ./cmd/reach-release sign --key "$out/lab.key" --password-file "$out/lab.pass" --manifest "$dir/manifest.json" --trusted-comment "reach-agent version=$v commit=lab" >/dev/null)
  (cd "$s" && go run ./cmd/reach-release verify --public-key "$labkey" --manifest "$dir/manifest.json" >/dev/null)
  echo "built $v (sequence $seq)"
}
release v1 "$out/src-new" "$base_seq"
release v2 "$out/src-new" "$((base_seq + 100))"
release v3 "$out/src-v3" "$((base_seq + 200))"
(cd "$out/src-new" && go run ./cmd/reach-release render-setup --manifest "$out/rel/v0.3.0-lab.v1/manifest.json" \
   --api-url https://lab.invalid --out-dir "$out/render")
# render-setup only accepts https (production); the lab hub is plain http on
# loopback, which setup.sh accepts for exactly 127.0.0.1.
sed "s|https://lab.invalid|$api|g" "$out/render/setup.sh" > "$out/setup.sh"
sed "s|https://lab.invalid|$api|g" "$out/render/setup.ps1" > "$out/setup.ps1"
grep -q "$labkey" "$out/setup.sh"
echo "lab build ready in $out"
