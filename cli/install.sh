#!/usr/bin/env bash
set -euo pipefail

repo="mupt-ai/context-drop"
version="${CONTEXT_DROP_VERSION:-}"
install_dir="${CONTEXT_DROP_INSTALL_DIR:-${INSTALL_DIR:-}}"

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "context-drop installer requires '$1'" >&2
    exit 1
  fi
}

need curl
need install
need tar
need mktemp

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$os" in
  darwin) archive_os="macOS" ;;
  linux) archive_os="linux" ;;
  *)
    echo "unsupported OS for context-drop install: $os" >&2
    exit 1
    ;;
esac

case "$(uname -m)" in
  x86_64|amd64) arch="x86_64" ;;
  aarch64|arm64) arch="arm64" ;;
  *)
    echo "unsupported architecture for context-drop install: $(uname -m)" >&2
    exit 1
    ;;
esac

if [[ -z "$version" ]]; then
  latest_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${repo}/releases/latest")"
  version="${latest_url##*/}"
fi
if [[ "$version" != v* ]]; then
  version="v${version}"
fi
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9._+-]+)?$ ]]; then
  echo "could not resolve context-drop release version: $version" >&2
  exit 1
fi

archive_version="${version#v}"
archive="context-drop_${archive_version}_${archive_os}_${arch}.tar.gz"
checksums="context-drop_${archive_version}_checksums.txt"
base_url="https://github.com/${repo}/releases/download/${version}"

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

curl -fsSL "${base_url}/${archive}" -o "${tmpdir}/${archive}"
curl -fsSL "${base_url}/${checksums}" -o "${tmpdir}/${checksums}"

expected="$(awk -v file="$archive" '$NF == file || $NF == "*" file { print $1; exit }' "${tmpdir}/${checksums}")"
if [[ -z "$expected" ]]; then
  echo "checksum file does not contain ${archive}" >&2
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  actual="$(sha256sum "${tmpdir}/${archive}" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  actual="$(shasum -a 256 "${tmpdir}/${archive}" | awk '{print $1}')"
else
  echo "context-drop installer requires 'sha256sum' or 'shasum' to verify downloads" >&2
  exit 1
fi
if [[ "$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')" ]]; then
  echo "checksum mismatch for ${archive}" >&2
  exit 1
fi

tar -xzf "${tmpdir}/${archive}" -C "$tmpdir"
if [[ ! -f "${tmpdir}/cdrop" ]]; then
  echo "release archive does not contain the cdrop binary" >&2
  exit 1
fi

if [[ -z "$install_dir" ]]; then
  if [[ "$(id -u)" == "0" || -w "/usr/local/bin" ]]; then
    install_dir="/usr/local/bin"
  else
    install_dir="${HOME:-$PWD}/.local/bin"
  fi
fi

mkdir -p "$install_dir"
new_bin="${install_dir}/.cdrop.new.$$"
install -m 0755 "${tmpdir}/cdrop" "$new_bin"
mv "$new_bin" "${install_dir}/cdrop"

echo "cdrop ${version} installed at ${install_dir}/cdrop"

# The CLI was called context-drop before it was cdrop. An old install's agent configs and daemon still run
# that name, so leave a link there until `cdrop setup` points them at cdrop.
old="${install_dir}/context-drop"
if [[ -e "$old" || -L "$old" ]]; then
  ln -sfn cdrop "$old"
  echo "context-drop is now a link to cdrop. Run 'cdrop setup' to update this machine's agents to the new name."
fi
if [[ -n "${GITHUB_PATH:-}" ]]; then
  echo "$install_dir" >> "$GITHUB_PATH"
fi
if ! command -v cdrop >/dev/null 2>&1; then
  echo "Add ${install_dir} to your PATH to run 'cdrop' from anywhere."
fi
"${install_dir}/cdrop" version >/dev/null

# `curl … | bash -s setup` goes on to run `cdrop setup`, by its full path, since it may not be on PATH yet.
# This script is what is on standard input, so setup is given the terminal, when there is one.
if [[ $# -gt 0 ]]; then
  # exec, so a signal reaches setup and not a shell in front of it. No trap runs after that, so clean up now.
  input=/dev/null
  if { : </dev/tty; } 2>/dev/null; then input=/dev/tty; fi
  rm -rf "$tmpdir"
  trap - EXIT
  exec "${install_dir}/cdrop" "$@" <"$input"
fi
echo
echo "Next, run:"
echo "  cdrop setup"
echo
echo "Coding agents: 'cdrop setup --help' has the commands that need no terminal."
