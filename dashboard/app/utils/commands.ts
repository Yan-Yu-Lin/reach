// Commands the dashboard copies to the clipboard. setup.sh is a bash script
// (set -Eeuo pipefail, arrays), so it must be piped into bash, never sh: on Debian and
// Ubuntu sh is dash and dies on line 2.

type MachineLike = { mode?: string; distro?: string }

function isWindows(m: MachineLike) {
  return /windows/i.test(m.distro || '')
}

function base(url: string) {
  return url.replace(/\/+$/, '')
}

// setup.sh is published as a GitHub release asset by the agent release
// (daybreak P2-F): the script that runs as root on a target then does not
// come from the hub, so a compromised hub cannot swap it. The hub URL is
// baked into that script; `url` is only used when the API is not the
// default one, via --api-url.
export const SETUP_SH_URL = 'https://github.com/Yan-Yu-Lin/reach/releases/latest/download/setup.sh'

function apiFlag(url: string) {
  return url ? ` --api-url ${base(url)}` : ''
}

/** Fresh install. setup.sh finds sudo by itself and falls back to a user-mode install. */
export function setupCommand(url: string) {
  return `curl -fsSL ${SETUP_SH_URL} | bash -s -- --yes${apiFlag(url)}`
}

/** For networks that block SSH: tunnel over HTTPS (WebSocket) instead. Not about sudo. */
export function websocketSetupCommand(url: string) {
  return `${setupCommand(url)} --transport websocket`
}

export function windowsSetupCommand(url: string) {
  return `irm ${base(url)}/setup.ps1 | iex`
}

function shellAction(url: string, m: MachineLike, flag: '--repair' | '--uninstall', psFlag: '-Repair' | '-Uninstall') {
  if (isWindows(m)) return `iex "& { $(irm ${base(url)}/setup.ps1) } ${psFlag}"`
  // A user-mode agent lives in the user's home; running it through sudo would look in /root.
  const sudo = m.mode === 'user' ? '' : 'sudo '
  return `curl -fsSL ${SETUP_SH_URL} | ${sudo}bash -s -- ${flag}${apiFlag(url)}`
}

export function repairCommandFor(url: string, m: MachineLike) {
  return shellAction(url, m, '--repair', '-Repair')
}

export function uninstallCommandFor(url: string, m: MachineLike) {
  return shellAction(url, m, '--uninstall', '-Uninstall')
}
