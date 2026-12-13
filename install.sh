#!/bin/bash
# Installs Baton on this Mac and runs its setup. Usage:
#   curl -fsSL https://raw.githubusercontent.com/Sinu00/baton/main/install.sh | bash
# Setup then asks which iMessage chat is your agent. To skip the question, pass options to
# `baton setup` after "bash -s --", like: bash -s -- --handle +15555550100 --name Instinct
set -euo pipefail

REPO="${BATON_REPO:-Sinu00/baton}"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "Baton runs on macOS only (it reads and sends iMessages through the Messages app)." >&2
  exit 1
fi
case "$(uname -m)" in
  arm64) arch=arm64 ;;
  x86_64) arch=amd64 ;;
  *) echo "Unsupported Mac: $(uname -m)" >&2; exit 1 ;;
esac

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
url="https://github.com/$REPO/releases/latest/download/baton-darwin-$arch"
echo "Downloading Baton ($arch)…"
curl -fsSL "$url" -o "$tmp/baton"
chmod +x "$tmp/baton"

# With no options, setup lists your recent iMessage chats and asks which one is your agent.
"$tmp/baton" setup "$@"
