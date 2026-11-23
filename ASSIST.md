# Assist adaptation for Quasar Bridge v0.8.0

This branch adds ESPHome voice assistant support, offline recognition through a
separate HTTP helper, Home Assistant command probing and Music Assistant
playback. Configure endpoints and credentials for your installation using the
example configuration and environment settings.

Run `sh scripts/build-assist-package.sh` from the checkout to build the arm64
speaker package under `dist/`. Set `ARCH=armv7` for a 32-bit speaker. The
script tests the bridge and applies the buffered ALAC patch to
`station-airplay` in the temporary build tree.
