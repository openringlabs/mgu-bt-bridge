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
- **Wideband `mSBC` (`16 kHz HD Voice`):**
  - Advertise `AT+BAC=1,2` in [hfp.go](hfp.go), configure transparent HCI voice (`0x0003`) when `+BCS: 2` is selected, switch Interface `1` dynamically to `alt 5` (`49 B/ms`) or `alt 4` (`33 B/ms`) using discovered descriptor sizes (`2357:0604` exposes up to `alt 5`), and add Go mSBC decode/encode + `16 kHz <-> 24 kHz` FIR resampling.

---

### 2. Multi-Device Pairing & 2-Phone HFP Multipoint (AA on Phone 1, Calls-Only on Phone 2)
**Context:** Lower-stack tracking (`HCIManager.conns`, `L2CAPManager`, `RFCOMMManager`, `link_keys.json`) already keys per ACL handle / BD_ADDR, while keeping Phone 2 strictly Calls-only without triggering Android Auto must be enforced in software:
- **Per-device SDP filtering ([sdp.go](sdp.go)):** Inspect remote ACL handle/BD_ADDR on `L2CAPChannel`; advertise Android Auto (`4de17a00-52cb-11e6-bdf4-0800200c9a66`) only to the primary AA phone (or when no AA session is active), returning only HFP (`0x111E`) to Phone 2.
- **Refuse secondary AA Channel 1 ([aa.go](aa.go)):** Suppress `WifiStartRequest` / `WifiInfoResponse` (close/reject Channel 1) when another device already owns AA or Phone 2 is marked calls-only, so it never joins MGU Wi-Fi Direct or touches `aapd`.
- **Per-session HFP state ([hfp.go](hfp.go)):** Key SLC handshake state, `+CIND`/`+CIEV`/`RING` tracking, and `HandlePhoneButton` per `*RFCOMMSession` / ACL handle so two phones stay connected for calls concurrently.
- **Multi-phone paging ([hci.go](hci.go)):** Update `AutoConnectLoop` to connect up to 2 saved phones instead of stopping at `HasActiveConn()`, prioritizing the primary AA device first.
- **SCO arbitration ([audio.go](audio.go)):** Guard `AudioBridge.StartCall` so a ring/notification on Phone 2 does not preempt an active SCO call on Phone 1.

---

### 3. Verify Post-Park Android Auto Notification Tear-Down
**Status:** PWF watcher (`pwf_watcher.js` + `pwf.go` + `HCIManager.SetParked`) is implemented and live-verified at startup (`VehicleCondition -> 5 (WOHNEN)` under `-pwf-uid=5000`), while the phone's Android Auto notification still lingered after car switch-off in the initial test.
- **Next inspection:** Check `journalctl -u mgu-bt-bridge` across a full park cycle to confirm whether `VehicleCondition` transitions cleanly to `3`/`2`/`1` (`STANDFUNKTIONEN` / `PARKEN_BN_IO` / `PARKEN_BN_NIO`) or whether `aapd` Wi-Fi Direct (`172.16.222.97`) holds the AA socket open until KL30B pre-sleep ends.
