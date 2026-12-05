# HomeKit Secure Video (experimental)

reostream's HomeKit bridge can record cameras to iCloud through a home hub
(an Apple TV or HomePod) with HomeKit Secure Video (HKSV), in either of two
forms:

- **HKSV (legacy)**: the recording services HomeKit has had since iOS 13.
  Live view is H.264 over RTP; recordings are H.264, or H.265 for a camera
  that runs nothing else.
- **HKSV3**: the newer service set Apple's own cameras use. Live view is
  H.265 over Apple's multi-tier RTP; recordings are the camera's main
  stream, H.265 included. Some homes refuse to switch legacy recording on
  ("error updating the setting for this camera") and only record HKSV3
  cameras. Experimental: the Home app's remote viewing over WebRTC is not
  done, so viewing from away goes through the home hub's RTP relay.

Keep a camera with an H.264 stream on legacy, and use HKSV3 for a camera
that is H.265 only, or when the home will not record it on legacy.

## Turning it on

In the web UI: **Settings → HomeKit → Cameras**. Each camera has

- **Live view**: sub or main stream (legacy plays H.264 only, so an H.265
  main stream keeps the sub stream there; HKSV3 plays the first H.265 one);
- **Accessory**: on the bridge, or **standalone**: published on its own,
  with its own pairing (same setup code as the bridge, its own QR code on
  the page), its own port (`port + accessory id - 1`, so 51828 and up by
  default) and its pairing keys in `homekit/standalone/<camera>/`. HKSV3
  works best standalone;
- **Secure Video**: off, HKSV (legacy) or HKSV3.

Or in `config.toml`:

```toml
[homekit]
name = "reostream"
hksv = ["driveway"]           # legacy HKSV; "*" is every camera
hksv3 = ["frontdoor"]         # HKSV3; wins over hksv for a camera in both
standalone = ["frontdoor"]    # published as accessories of their own
doorbell = ["frontdoor"]      # a doorbell from the start, not from its first press
talk = []                     # talk button on, whatever the camera says
no_talk = []                  # talk button off, whatever the camera says
```

The talk button goes by the camera's own answer about having a speaker,
and a camera becomes a doorbell at its first press, since a Reolink
doorbell does not say it is one; `talk`, `no_talk` and `doorbell` (also
on the HomeKit page) set them by hand. An HKSV3 camera always has a talk
button: without the speaker service the Home app never starts its live
view, so `no_talk` does not take it away there.

A camera whose Secure Video mode changes, or that moves between the bridge
and standalone, has different services: remove it from the Home app and add
it again.

## How it works

- Recording starts when the hub sees the camera's **motion sensor** go on (or,
  on a doorbell, a press). Those come from the camera's own alarm events, so
  the camera login must be able to subscribe to alarms (an admin account on
  Reolink). A camera behind an NVR or Home Hub with no `motion_topic` has no
  motion sensor and never records.
- While recording is switched on in the Home app, reostream keeps the last
  4 seconds (HKSV3: 8) of the camera's stream in memory, as whole GOPs.
  Legacy records the **main** stream if it is H.264, else the sub stream,
  else an H.265 one; HKSV3 records the main stream whatever its codec.
  Nothing is transcoded: the camera's resolution and bitrate go to the hub as
  they are. H.265 fragments carry a `prft` box, which tvOS needs.
- Sound is the camera's own AAC-LC, sent only when the hub asks for sound
  ("Audio Recording" on), and only at 16 kHz (what the cameras tested send).
- When the hub asks, reostream sends an init segment, the prebuffer, then the
  live stream as fragmented MP4 (about 4 second fragments, each starting on
  a keyframe) over an encrypted HomeKit Data Stream, until the hub closes it.
  The data stream listens on a random TCP port per camera, so the hub must be
  able to reach the reostream host on any port.
- Stills follow the Home app: none while the camera is switched off there,
  and none of the kind (periodic or on an event) whose snapshot switch is off.
- The hub's choices (recording on/off, sound, the selected configuration,
  HKSV3's switches and motion zones) are kept in `homekit/hksv-<camera>.json`
  and restored at start.

## Log lines to look for

```
homekit: frontdoor: the hub chose 4s fragments, a 8s prebuffer, sound at 16000 Hz
homekit: frontdoor: HKSV3 on: buffering 8s
homekit: frontdoor: buffering H.265 for HomeKit Secure Video
homekit: frontdoor: recording to the hub (motion)
homekit: frontdoor: recording ended after 23s, 7 fragments: the hub closed it
```

`asked for media at ..., which is on no network of this host` means the
phone named an address reostream cannot reach (its cellular or VPN one);
live view then goes to the address the phone's HomeKit connection came
from. `recording refused: recording is off` means the Home app has recording off for
that camera; `a data stream connection ... matched no session` means the hub's
keys did not match (please report it). `REOSTREAM_HOMEKIT_DEBUG=1` in the
service's environment logs every HomeKit read and write, live view keys
included, so turn it off again after.

## Not done yet

- HKSV3's WebRTC (remote live view without the hub's relay) and its CMAF
  direct upload.
- No transcoding: HKSV3 live view needs an H.265 stream, legacy an H.264 one.
- Sound other than 16 kHz AAC-LC is left out of recordings.

References: HAP-NodeJS (Apache-2.0) for the legacy services and the data
stream, and an MIT-licensed fork of it for HKSV3's services, TLVs and the
`prft` requirement; read as references, the code is reostream's own.
