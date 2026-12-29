#!/bin/sh
# Runs the driver's tests against real sound servers with virtual devices.
# No sound hardware, no sound server already running and no root are needed.
#
#   internal/linuxaudio/testdata/pulse-test.sh [pulseaudio|pipewire|alsa]... [-- go test flags]
#
# Packages (Debian, Ubuntu):
#   pulseaudio:  pulseaudio pulseaudio-utils
#   pipewire:    pipewire pipewire-pulse wireplumber libspa-0.2-modules pulseaudio-utils dbus
#   alsa:        libasound2 (libasound2t64 on Ubuntu 24.04) libasound2-plugins, and pulseaudio
# Nix: nix develop .#servers
set -eu
cd "$(dirname "$0")/.."

kinds=
while [ $# -gt 0 ]; do
	case $1 in
	--) shift; break ;;
	*) kinds="$kinds $1"; shift ;;
	esac
done
[ -n "$kinds" ] || kinds="pulseaudio pipewire alsa"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -m 700 "$tmp/run" "$tmp/home"
gocache=$(go env GOCACHE)
gomodcache=$(go env GOMODCACHE)
export GOCACHE="$gocache" GOMODCACHE="$gomodcache" HOME="$tmp/home" XDG_RUNTIME_DIR="$tmp/run"
unset PULSE_SERVER PULSE_RUNTIME_PATH PIPEWIRE_REMOTE PIPEWIRE_RUNTIME_DIR PULSE_COOKIE PIPEWIRE_CORE WIREPLUMBER_CONFIG_DIR XDG_CONFIG_HOME XDG_STATE_HOME DBUS_SESSION_BUS_ADDRESS DISPLAY || true

for kind in $kinds; do
	echo "== $kind"
	case $kind in
	pulseaudio)
		GGAU_PULSE_TEST=pulseaudio go test -count=1 -run '^TestServer' "$@" .
		;;
	pipewire)
		# WirePlumber 0.4 quits when logind's directories are missing, as in a container.
		[ -d /run/systemd/seats ] || mkdir -p /run/systemd/seats /run/systemd/sessions \
			/run/systemd/users /run/systemd/machines 2>/dev/null || true
		GGAU_PULSE_TEST=pipewire dbus-run-session -- go test -count=1 -run '^TestServer' "$@" .
		;;
	alsa)
		cp testdata/asoundrc "$HOME/.asoundrc"
		GGAU_ALSA_TEST=1 GGAU_PULSE_TEST=pulseaudio go test -count=1 -run '^TestALSA' "$@" .
		;;
	*)
		echo "unknown server $kind" >&2
		exit 2
		;;
	esac
done
