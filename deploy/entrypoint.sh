#!/bin/sh
# TeleMeetBot container entrypoint.
#
# Starts Xvfb on :99 BEFORE the bot, so a headful Chromium
# (browser.headless: false, browser.display: ":99") has a real X
# display to attach to. Google treats headless Chrome as a bot signal;
# a headed browser under Xvfb removes it.
#
# Xvfb runs even when the bot is configured headless — an idle X server
# costs ~10 MB and keeps the behaviour identical for both modes.
# If Xvfb does not come up the container fails loudly (exit 1) instead
# of silently falling back to headless.
#
# tini stays the supervisor (PID 1): this script execs it with the
# container CMD, and Xvfb runs as its child so it is reaped with the bot.
#
# Overrides (env): XVFB_DISPLAY (default :99), XVFB_SCREEN
# (default 1920x1080x24, matching browser.window_width/height).
set -eu

XVFB_DISPLAY="${XVFB_DISPLAY:-:99}"
XVFB_SCREEN="${XVFB_SCREEN:-1920x1080x24}"

DISPLAY_NO="${XVFB_DISPLAY#:}"
SOCKET="/tmp/.X11-unix/X${DISPLAY_NO}"

mkdir -p /tmp/.X11-unix

Xvfb "${XVFB_DISPLAY}" -screen 0 "${XVFB_SCREEN}" -ac -nolisten tcp &
XVFB_PID=$!

# Wait up to ~10s for the X socket, then fail loudly. The process is
# checked FIRST in every iteration: the socket may already exist from
# another X server on the same display, and only our own Xvfb being
# alive proves the display is ours.
i=0
while :; do
    if ! kill -0 "${XVFB_PID}" 2>/dev/null; then
        echo "entrypoint: FATAL: Xvfb on ${XVFB_DISPLAY} exited during startup" >&2
        exit 1
    fi
    if [ -S "${SOCKET}" ]; then
        break
    fi
    i=$((i + 1))
    if [ "${i}" -ge 100 ]; then
        echo "entrypoint: FATAL: Xvfb on ${XVFB_DISPLAY} did not come up (no ${SOCKET} after 10s)" >&2
        kill "${XVFB_PID}" 2>/dev/null || true
        exit 1
    fi
    sleep 0.1
done

# Settle: an Xvfb that loses the display to a server already running
# there exits within milliseconds, after the (pre-existing) socket was
# already visible. Confirm ours is still alive before declaring success.
sleep 0.2
if ! kill -0 "${XVFB_PID}" 2>/dev/null; then
    echo "entrypoint: FATAL: Xvfb on ${XVFB_DISPLAY} exited during startup (display already in use?)" >&2
    exit 1
fi

echo "entrypoint: Xvfb running on ${XVFB_DISPLAY} (pid ${XVFB_PID}, screen ${XVFB_SCREEN})"

exec /usr/bin/tini -- "$@"
