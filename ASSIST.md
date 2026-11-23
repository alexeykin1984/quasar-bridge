# Assist adaptation for Quasar Bridge v0.8.0

## Build and install the speaker package

Use a rooted speaker with SSH access. On a computer with Docker, Git and curl,
run the following from this checkout. Replace `SPEAKER_HOST` with the speaker's
SSH address and adjust the port if needed.

```sh
sh scripts/build-assist-package.sh
QUASAR_RELEASE_URL="file://$(pwd)/dist" sh install.sh root@SPEAKER_HOST -p 2222
```

The build defaults to ARM64. Set `ARCH=armv7` for a 32-bit speaker. The build
script applies the buffered ALAC patch to `station-airplay` and runs the Go
tests. The installer verifies the locally built archive and runs the setup
wizard on the speaker.

## Home Assistant Assist and ESPHome

1. In Home Assistant, create a long-lived access token for the bridge. Use a
   user with access to the entities you want to control. Expose those entities
   to Assist and assign the speaker to its room.
2. On the speaker, configure `/data/opt/quasar-bridge/runtime.env`. Replace the
   placeholders with your own values and keep the token file private.

   ```sh
   QUASAR_HOME_ASSIST_URL=http://HOME_ASSISTANT_HOST:8123
   QUASAR_HOME_ASSIST_TOKEN=YOUR_HOME_ASSISTANT_TOKEN
   QUASAR_HOME_ASSIST_LANGUAGE=ru
   QUASAR_HOME_ASSIST_FALLBACK=none
   QUASAR_ESPHOME_LISTEN=:6053
   QUASAR_ESPHOME_FRIENDLY_NAME='Living room speaker'
   QUASAR_ESPHOME_AREA='Living room'
   ```

   Set `QUASAR_HOME_ASSIST_DEVICE_ID` to the speaker's Home Assistant device ID
   if room-relative Assist commands need the speaker's device context.
   To use a sound for smart-home confirmation, enable the confirmation sound
   switch in the ESPHome device or set `QUASAR_HOME_ASSIST_QUIET=1`. Choose the
   sound in ESPHome or via `QUASAR_HOME_ASSIST_QUIET_SOUND`.
3. Restart the bridge. Add the discovered ESPHome device in Home Assistant,
   or add it manually using the speaker address and port 6053. The bridge's
   ESPHome endpoint uses no encryption key. Keep it on a trusted local network.

## Offline recognition and known Home Assistant commands

The bridge needs a separate HTTP helper reachable from the speaker.
The `quasar-offline` helper, its Docker Compose stack, GigaAM and the
Speech-to-Phrase template exporter are separate from this repository.
The bridge uses the helper's `/healthz`, `/stt`, `/tts` and `/match`
endpoints. It does not connect directly to a Wyoming STT port.

Once the helper is running, set these values in the speaker's `runtime.env`
and restart the bridge. Use the same shared secret on the helper and speaker.

```sh
QUASAR_OFFLINE_HELPER=http://OFFLINE_HELPER_HOST:8790
QUASAR_OFFLINE_SECRET=YOUR_HELPER_SECRET
```

For routing custom phrases online, enable **Known Home Assistant commands**
under **Settings → Routing** in Diagnostics. Save a conversation sentence
trigger in Home Assistant, for example `(включи|приготовь|сделай) какао`.
The helper must refresh its template data for `/match` to pick up the change.
The refresh interval is configured on the helper stack. In the deployment
using Speech-to-Phrase 2.2.0 it checks Home Assistant every 60 seconds and
publishes the new templates after compiling the grammar.

## Music Assistant

1. Set up Music Assistant and its Home Assistant integration. Enable AirPlay
   on the bridge, discover the speaker in Music Assistant, and verify playback.
   For this buffered receiver, select **AirPlay 2 — PTP timing** if the player
   offers a timing mode.
2. Set `QUASAR_MUSIC_ASSISTANT_PLAYER` in `runtime.env` to the Music Assistant
   player's `media_player.*` entity ID in Home Assistant. Restart the bridge.
3. In Diagnostics, check **Settings → Routing → Routing rules**. Copy the
   `my_music` rule from [config.example.json](config.example.json) into an
   existing configuration if it is missing. Place it ahead of rules that could
   catch the same phrase and apply the settings. The named regex group
   `query` is passed to Music Assistant search.

Try «Алиса, включи мою музыку Alphaville», then «Алиса, дальше»,
«Алиса, пауза» and «Алиса, стоп».
