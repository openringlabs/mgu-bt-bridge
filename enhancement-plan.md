# `mgu-bt-bridge` Enhancement Plan

**Current Baseline:** `v1.9.0` (Wideband `mSBC` 16 kHz HD Voice, Echo/NREC fixes, `-aa-min-pwf=7` & `Vehicle2.statusKeySearch` key gate, steering-wheel `TEL` auto-snapback)  
**Target Hardware:** BMW MGU iDrive 7 (`x86_64` Apollo Lake)  
**Phone Tested:** Samsung Android 16  
**Supported Dongles:**
- `CSR8510` (`0a12:0001 Rev=1.34`, live-verified in `v1.3.0`)
- `TP-Link UB500 / UB5A` (`2357:0604`, Realtek `RTL8761B / RTL8761BU`, live-verified on MGU: SSP, AA Wireless, `type=2` eSCO wideband `mSBC` `16 kHz HD Voice` with `alt 4` `33 B/ms` USB ISO framing, steering-wheel `ATA` / `AT+CHUP`)

---

## Completed Enhancements

### Wideband `mSBC` (`16 kHz HD Voice`), Echo/NREC Fixes & Downlink Diagnostics (`v1.5.0`)
- Implemented `AT+BAC=1,2` negotiation (`hfp.go`, gated by `USBTransport.SupportsWBS()` and `-wbs`), transparent HCI voice `0x0003` + T2 eSCO parameters (`hci.go`), `alt 4` (`33 B/ms`) / `alt 5` (`49 B/ms`) / `alt 3` (`25 B/ms`) SCO ISO selection (`usb.go`), pure-Go `mSBC` codec (`msbc.go`), and `16 kHz <-> 24 kHz` FIR resampling (`dsp.go`, `audio.go`) while preserving `CVSD` (`8 kHz`) fallback on legacy BT 2.0 adapters (`CSR8510`).
- Fixed `msbc.go` `DecodeFrame` synthesis filterbank sign/phase (`i+4` cosine index and `-8.0` accumulation sign, verified against `ffmpeg` to `0.83 LSB`), added `AT+NREC=0` after HFP SLC (`-hfp-nrec=false` default) so only the car's ECNR runs, and lowered SmartX ALSA playback latency (`PLAY_LATENCY_US=30000`, `PREFILL_FRAMES=144` in `am_alsa_bridge.py`).
- **Live MGU verification (`11d6a44`):** Three consecutive wideband `mSBC` calls (`handle=0x0003`/`0x0004`/`0x0005`, `tx=60, rx=60`, `alt=4 33 B/ms`) delivered clean full-duplex voice with `bad=0`, `resync=0`, `isoErr=0`, `downDrop=0`, `txErr=0`, `txDrop=0`, `micPeak` up to `15927`, and zero `[ALSA-XRUN]`s.

### Key/Ignition & Interior Key-Fob AA Gate (`v1.5.0`)
- Implemented and live-verified `pwf_watcher.js` + `pwf.go` + `HCIManager.SetParked` subscribing to `VehicleCondition` (`0x1531`) and `Vehicle2.statusKeySearch` under `-pwf-uid=5000`.
- With `-aa-min-pwf=7` and `-aa-key-gate=true`, AA stays held when `VehicleCondition=5 (WOHNEN)` with the key outside (`0 NICHT_GEFUNDEN` / `1 UNBEKANNT` / `15 UNBEFUELLT`), and starts during `WOHNEN=5` as soon as `statusKeySearchIndoor` reports the key fob inside (`4 GEFUNDEN` / `3 SICHER_IM_INNENRAUM`) or when `VehicleCondition >= 7` (failing open if PWF watcher cannot start).

### Steering-Wheel `TEL` Button (`0xb505`) Auto-Snap-Back (`AndroidAutoProjectedManager` `0xfb73`, `v1.9.0`)
- Live MGU capture showed AA projection uses `HMIContext.currentGraphicalContext.visibleContext = 21844` (`isVideoStreaming = true`), and pressing `TEL` opens the native `MY_CAR` device popup (`visibleContext = 20660`, dropping `isVideoStreaming` to `false`). Direct `HMIControl` (`0xb039`) jump to `21844` bounces back to `20588` while `aapd` has focus released; calling `AndroidAutoProjectedManager.requestProjectedUi({ screen: "MAPS" })` (`0xfb73`, permitted for `uid=5000`) reclaims projection (`20660 -> 20588 -> 21844`).
- Implemented `-tel-snapback` (default `true`) in `pwf_watcher.js`, `pwf.go`, and `main.go`, live-verified on the MGU (`[HMI] TEL popup (popup+stream_off, ctx=20660) -> requestProjectedUi(MAPS)`).

---

## Remaining Enhancements

### 1. Multi-Device Pairing & 2-Phone HFP Multipoint (AA on Phone 1, Calls-Only on Phone 2)
**Context:** Lower-stack tracking (`HCIManager.conns`, `L2CAPManager`, `RFCOMMManager`, `link_keys.json`) already keys per ACL handle / BD_ADDR, while keeping Phone 2 strictly Calls-only without triggering Android Auto must be enforced in software:
- **Per-device SDP filtering ([sdp.go](sdp.go)):** Inspect remote ACL handle/BD_ADDR on `L2CAPChannel`; advertise Android Auto (`4de17a00-52cb-11e6-bdf4-0800200c9a66`) only to the primary AA phone (or when no AA session is active), returning only HFP (`0x111E`) to Phone 2.
- **Refuse secondary AA Channel 1 ([aa.go](aa.go)):** Suppress `WifiStartRequest` / `WifiInfoResponse` (close/reject Channel 1) when another device already owns AA or Phone 2 is marked calls-only, so it never joins MGU Wi-Fi Direct or touches `aapd`.
- **Per-session HFP state ([hfp.go](hfp.go)):** Key SLC handshake state, `+CIND`/`+CIEV`/`RING` tracking, and `HandlePhoneButton` per `*RFCOMMSession` / ACL handle so two phones stay connected for calls concurrently.
- **Multi-phone paging ([hci.go](hci.go)):** Update `AutoConnectLoop` to connect up to 2 saved phones instead of stopping at `HasActiveConn()`, prioritizing the primary AA device first.
- **SCO arbitration ([audio.go](audio.go)):** Guard `AudioBridge.StartCall` so a ring/notification on Phone 2 does not preempt an active SCO call on Phone 1.

---

### 2. Remaining Live Checks & Per-Dongle Link Keys
- **Post-park `aapd` teardown & cabin entry check:** Confirm AA starts immediately upon sitting inside in `WOHNEN=5` without pressing Start, stays held when walking away, and check whether `aapd` Wi-Fi Direct (`172.16.222.97`) tears down cleanly across PWF `3`/`2`/`1` (`SetParked`).
- **Optional `CSR8510` (`0a12:0001`) re-test & per-dongle link keys:** Live-confirm `SupportsWBS()` auto-fallback to `AT+BAC=1` CVSD on the BT 2.0 dongle after the wideband refactor, and optionally key `link_keys.json` by `(local BD_ADDR, phone BD_ADDR)` if swapping dongles frequently.
