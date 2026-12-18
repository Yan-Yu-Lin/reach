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

// Where setup.sh comes from (daybreak P2-F). Once an agent release has been
// published, it is a GitHub release asset: the script that runs as root on a
// target then does not come from the hub, so a compromised hub cannot swap
// it. The deploy sets NUXT_PUBLIC_SETUP_SH_URL to that URL only when a public
// agent release exists (or the same deploy promotes one); before that it is
// empty and the hub's own /setup.sh is used, so the line never points at a
// release that does not exist yet (astra Stage 5 P1-01).
export const GITHUB_SETUP_SH_URL = 'https://github.com/Yan-Yu-Lin/reach/releases/latest/download/setup.sh'

function setupSource(url: string, setupShUrl?: string) {
  if (setupShUrl) return { src: setupShUrl, api: url ? ` --api-url ${base(url)}` : '' }
  return { src: `${base(url)}/setup.sh`, api: '' }
}

/** Fresh install. setup.sh finds sudo by itself and falls back to a user-mode install. */
export function setupCommand(url: string, setupShUrl?: string) {
  const s = setupSource(url, setupShUrl)
  return `curl -fsSL ${s.src} | bash -s -- --yes${s.api}`
}

/** For networks that block SSH: tunnel over HTTPS (WebSocket) instead. Not about sudo. */
export function websocketSetupCommand(url: string, setupShUrl?: string) {
  return `${setupCommand(url, setupShUrl)} --transport websocket`
}

// setup.ps1 is published next to setup.sh in the same GitHub release, with the
// API URL and agent hashes baked in, so it needs no arguments.
function ps1Source(url: string, setupShUrl?: string) {
  if (setupShUrl && /\/setup\.sh$/.test(setupShUrl)) return setupShUrl.replace(/setup\.sh$/, 'setup.ps1')
  return `${base(url)}/setup.ps1`
}

export function windowsSetupCommand(url: string, setupShUrl?: string) {
  return `irm ${ps1Source(url, setupShUrl)} | iex`
}

function shellAction(url: string, m: MachineLike, flag: '--repair' | '--uninstall', psFlag: '-Repair' | '-Uninstall', setupShUrl?: string) {
  if (isWindows(m)) return `iex "& { $(irm ${ps1Source(url, setupShUrl)}) } ${psFlag}"`
  // A user-mode agent lives in the user's home; running it through sudo would look in /root.
  const sudo = m.mode === 'user' ? '' : 'sudo '
  const s = setupSource(url, setupShUrl)
  return `curl -fsSL ${s.src} | ${sudo}bash -s -- ${flag}${s.api}`
}

export function repairCommandFor(url: string, m: MachineLike, setupShUrl?: string) {
  return shellAction(url, m, '--repair', '-Repair', setupShUrl)
}

export function uninstallCommandFor(url: string, m: MachineLike, setupShUrl?: string) {
  return shellAction(url, m, '--uninstall', '-Uninstall', setupShUrl)
}
