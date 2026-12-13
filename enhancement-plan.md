# `mgu-bt-bridge` Enhancement Plan

**Current Baseline:** `v1.3.0` + Realtek `RTL8761B/RTL8761BU` userspace support  
**Target Hardware:** BMW MGU iDrive 7 (`x86_64` Apollo Lake)  
**Phone Tested:** Samsung Android 16  
**Supported Dongles:**
- `CSR8510` (`0a12:0001 Rev=1.34`, live-verified in `v1.3.0`)
- `TP-Link UB500 / UB5A` (`2357:0604`, Realtek `RTL8761B / RTL8761BU`, live-verified on MGU: SSP `0x0c56`, AA Wireless, `type=2` eSCO full-duplex call audio with `alt 3` / `72 B` USB ISO framing, steering-wheel `AT+CHUP`)

---

## Remaining Enhancements

### 1. Downlink Call Audio Diagnostics & Wideband `mSBC` (`16 kHz HD Voice`)
**Context:** With `TP-Link UB500` (`2357:0604`, `type=2` eSCO), downlink speaker quality improved significantly and full-duplex mic uplink works (`0` drops/errors). Next steps focus on HD Voice (`mSBC`) and buffer tuning:

**Next Steps:**
- **Software diagnostics (downlink clock/buffer stability):**
  - Inspect `journalctl -u mgu-bt-bridge` during extended calls for any `[ALSA-XRUN]` underrun logs or clock drift between USB ISO and SmartX `24 kHz`.
  - Evaluate whether an adaptive playback ring / soft-resampler is needed for multi-minute calls.
- **Wideband `mSBC` (`16 kHz HD Voice`) & Echo/Robotic Playback Fixes — Implemented, pending live MGU verification:**
  - Implemented `AT+BAC=1,2` negotiation (`hfp.go`, gated by `USBTransport.SupportsWBS()` and `-wbs`), transparent HCI voice `0x0003` + T2 eSCO parameters (`hci.go`), `alt 4` (`33 B/ms`) / `alt 5` (`49 B/ms`) / `alt 3` (`25 B/ms`) SCO ISO selection (`usb.go`), pure-Go `mSBC` codec (`msbc.go`), and `16 kHz <-> 24 kHz` FIR resampling (`dsp.go`, `audio.go`) while preserving `CVSD` (`8 kHz`) fallback on legacy BT 2.0 adapters (`CSR8510`).
  - Fixed `msbc.go` `DecodeFrame` synthesis filterbank sign/phase (`i+4` cosine index and `-8.0` accumulation sign, verified bit-exact against `ffmpeg` to `0.83 LSB`), added `AT+NREC=0` after HFP SLC (`-hfp-nrec=false` default) so only the car's ECNR runs, and lowered SmartX ALSA playback latency (`PLAY_LATENCY_US=30000`, `PREFILL_FRAMES=144` in `am_alsa_bridge.py`).
  - **Next check on live MGU:** Confirm clean wideband `mSBC` voice without robotic artifact/echo, and verify `[AUDIO-STATS]` zero XRUNs/drops.

---

### 2. Multi-Device Pairing & 2-Phone HFP Multipoint (AA on Phone 1, Calls-Only on Phone 2)
**Context:** Lower-stack tracking (`HCIManager.conns`, `L2CAPManager`, `RFCOMMManager`, `link_keys.json`) already keys per ACL handle / BD_ADDR, while keeping Phone 2 strictly Calls-only without triggering Android Auto must be enforced in software:
- **Per-device SDP filtering ([sdp.go](sdp.go)):** Inspect remote ACL handle/BD_ADDR on `L2CAPChannel`; advertise Android Auto (`4de17a00-52cb-11e6-bdf4-0800200c9a66`) only to the primary AA phone (or when no AA session is active), returning only HFP (`0x111E`) to Phone 2.
- **Refuse secondary AA Channel 1 ([aa.go](aa.go)):** Suppress `WifiStartRequest` / `WifiInfoResponse` (close/reject Channel 1) when another device already owns AA or Phone 2 is marked calls-only, so it never joins MGU Wi-Fi Direct or touches `aapd`.
- **Per-session HFP state ([hfp.go](hfp.go)):** Key SLC handshake state, `+CIND`/`+CIEV`/`RING` tracking, and `HandlePhoneButton` per `*RFCOMMSession` / ACL handle so two phones stay connected for calls concurrently.
- **Multi-phone paging ([hci.go](hci.go)):** Update `AutoConnectLoop` to connect up to 2 saved phones instead of stopping at `HasActiveConn()`, prioritizing the primary AA device first.
- **SCO arbitration ([audio.go](audio.go)):** Guard `AudioBridge.StartCall` so a ring/notification on Phone 2 does not preempt an active SCO call on Phone 1.

---

### 3. Key/Ignition Gate & Post-Park Android Auto Tear-Down
**Status:** PWF watcher (`pwf_watcher.js` + `pwf.go` + `HCIManager.SetParked`) is implemented and live-verified at startup (`VehicleCondition -> 5 (WOHNEN)` under `-pwf-uid=5000`), and `-aa-min-pwf=7` (default `7=PAD`/key in car) now holds `AutoConnectLoop` and `AAHandler` `WifiStartRequest` until `VehicleCondition >= 7` (failing open if PWF watcher cannot start).
- **Next inspection:** Check `journalctl -u mgu-bt-bridge` across a full unlock (`5 WOHNEN` -> AA held) -> ignition (`7+` -> AA starts) -> park cycle (`3`/`2`/`1` -> `SetParked`) to confirm live gating and whether `aapd` Wi-Fi Direct (`172.16.222.97`) releases cleanly.
