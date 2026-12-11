#!/bin/sh
set -eu
umask 077
server='__GARDEN_URL__'
if [ "$(id -u)" = 0 ] && [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
  exec sudo -H -u "$SUDO_USER" sh "$0"
fi
case "$server" in
  https://*|http://127.0.0.1:*|http://localhost:*) ;;
  *) echo "Use HTTPS or a loopback development URL" >&2; exit 1 ;;
esac
case "$(uname -s)" in Darwin) os=darwin ;; Linux) os=linux ;; *) exit 1 ;; esac
case "$(uname -m)" in arm64|aarch64) arch=arm64 ;; amd64|x86_64) arch=amd64 ;; *) exit 1 ;; esac
dir="$HOME/.garden-host"
mkdir -p "$dir/bin"
tmp=$(mktemp "$dir/bin/.download.XXXXXX")
trap 'rm -f "$tmp"' EXIT
curl -fsS "$server/host-downloads/garden-host-$os-$arch" -o "$tmp"
chmod 700 "$tmp"
mv "$tmp" "$dir/bin/garden-host"
if [ ! -f "$dir/identity.json" ]; then
  "$dir/bin/garden-host" enroll --server "$server"
fi
case "$os" in
linux)
  mkdir -p "$HOME/.config/systemd/user"
  cat > "$HOME/.config/systemd/user/garden-host.service" <<'UNIT'
[Unit]
Description=Garden host client
[Service]
ExecStart=%h/.garden-host/bin/garden-host run
Restart=on-failure
RestartSec=3
[Install]
WantedBy=default.target
UNIT
  systemctl --user daemon-reload
  systemctl --user enable --now garden-host.service
  ;;
darwin)
  plist="$HOME/Library/LaunchAgents/dev.garden.host.plist"
  mkdir -p "$HOME/Library/LaunchAgents"
  /usr/bin/plutil -create xml1 "$plist"
  /usr/bin/plutil -insert Label -string dev.garden.host "$plist"
  /usr/bin/plutil -insert ProgramArguments -json '[]' "$plist"
  /usr/bin/plutil -insert ProgramArguments.0 -string "$dir/bin/garden-host" "$plist"
  /usr/bin/plutil -insert ProgramArguments.1 -string run "$plist"
  /usr/bin/plutil -insert EnvironmentVariables -json '{}' "$plist"
  /usr/bin/plutil -insert EnvironmentVariables.PATH -string "$PATH" "$plist"
  /usr/bin/plutil -insert KeepAlive -bool true "$plist"
  /usr/bin/plutil -insert StandardErrorPath -string "$dir/service.log" "$plist"
  launchctl bootout "gui/$(id -u)/dev.garden.host" 2>/dev/null || true
  launchctl bootstrap "gui/$(id -u)" "$plist"
  ;;
esac
