# `mgu-bt-bridge` Fix & Improvement Plan

**Baseline Committed:** `v1.3.0` (`mgu-bt-bridge`)  
**Target Hardware:** BMW MGU iDrive 7 (`x86_64` Apollo Lake)  
**Phone Tested:** Samsung Android 16  
**Current Dongle:** CSR8510 USB (`0a12:0001 Rev=1.34`, BT 2.0, `PIN=0000`)  
**Planned Upgrade:** TP-Link UB400 (`CSR8510 A10`, BT 4.0, `0a12:0001`)

---

## Current Working Baseline (`v1.3.0`)
- **Wireless Android Auto + HFP SLC:** Both connect reliably and auto-page on startup / wake (`AT+BRSF=183`, `AT+BAC=1`, `AT+CIND`, `AT+CMER=3,0,0,1`, `AT+CHLD=?`, `AT+CLIP=1`, `AT+VGS=15`, RFCOMM 3-bit `PN` `K=7` credit fix, UIH `C/R` fix).
- **Live Full-Duplex Call Audio + Telephony Supersede:** Routed via `eSimCallSource` (`291` -> `1024`, pauses FM/DAB Radio) and `smartx:eSimCallSource_CF_24_MONO` / `smartx:eSimCallSink_CF_24_MONO` (Gemini mic unaffected), with 6-tap Blackman-windowed sinc FIR downlink (`8 kHz -> 24 kHz`), 7-tap FIR uplink (`24 kHz -> 8 kHz`), `StartSCO` before `am_alsa_bridge.py` + `CHUNK_FRAMES=72` (`3 ms`) pacing (`PLAY_LATENCY_US=48000` + `12 ms` prefill, `CAP_LATENCY_US=18000`), and zero startup mic lag.
- **Steering-Wheel Phone Button (`ATA` / `AT+CHUP`):** `pwf_watcher.js` (`uid=5000`) subscribes to `SteeringWheelPushButton` (`0xb505`, `statusTelephoneButton`) and `VehicleCondition` (`0x1531`), with live-verified incoming call Answer and active Hangup.

---

## Remaining Fixes & Priority Order

### 1. Switch Call Routing to `eSimCallSource` (`291`) & `eSimCallSink` (`398`) *(Done — Live Verified 2026-12-07)*
**Fixes verified:**
1. **FM/DAB Radio pauses during calls:** `eSimCallSource` (`sourceID=291`) carries `0x12 = 2` (Telephony Supersede) and pauses Radio on `connect(291, 1024)` / resumes on `disconnect`.
2. **Gemini / Voice Assistant mic works normally:** Isolating call playback/capture onto `smartx:eSimCallSource_CF_24_MONO` / `smartx:eSimCallSink_CF_24_MONO` stopped colliding with `aapd`'s `AndroidAutoVoice` (`274`) / `AndroidAutoSink` (`390`).

---

### 2. Next Focus: Downlink Playback Cracking/Quality & BT 4.0 Upgrade (TP-Link UB400 / CSR8510 A10)
**Observed status:** Remote party reported good voice quality (uplink/latency resolved in `v1.3.0`); remaining issue is **cracking sound, hiss, and low fidelity on speaker playback (downlink)**.

**Software Diagnostics (Current & UB400):**
- Inspect `journalctl -u mgu-bt-bridge` during a call for `[ALSA-XRUN]` playback underrun logs, `rxBad`, `resync`, and `downDrop`.
- Verify whether USB 4 ms ISO vs SmartX 24 kHz clock mismatch requires a small adaptive playback ring / soft-resampler or DC/step-artifact smoothing in `downlinkLoop`.

**TP-Link UB400 (`CSR8510 A10`, BT 4.0) Roadmap:**
- Verify genuine A10 chip on MGU (`0a12:0001`, `LMP 0x06`, `Write_Simple_Pairing_Mode` `0x0c56` succeeds without `PIN=0000`) and inspect Interface 1 ISO altsettings (`alt 1..5` for higher bandwidth).
- Test **`type=2` eSCO (`EV3` / `2-EV3`)** CRC + RF retransmissions to eliminate `type=0` CVSD bit-error cracking/static in car speakers.
- Enable **16 kHz wideband mSBC (`HD Voice`)**: advertise `AT+BAC=1,2`, configure transparent HCI voice (`0x0003`) on mSBC selection (`+BCS: 2`), select matching USB ISO altsetting, and add Go mSBC decode/encode + `16 kHz <-> 24 kHz` FIR resampling.

---

### 3. Steering Wheel Call Button (`Phone` / `Hangup` — *Done, Live Verified 2026-12-07*)
**Findings & Implementation:**
- `/etc/vsomeip/5000_5000/vsomeip_security.json` grants `uid=5000, gid=5000` access to `SteeringWheelPushButton` (`0xb505`), `FrontCCU` (`0xb508`), `VehicleCondition` (`0x1531`), and `AudioManager` (`0xf906`) (`uid=12201` only allowed `0x1531`).
- `/var/opt/public/oap/oap_12206/someipInterfaces/de_bmw_infotainment_controlelements_SteeringWheelPushButton.json` exposes `statusTelephoneButton` (`operationPushButtonTelephoneSteeringWheel`: `KEINE_AKTION=0`, `TASTER_TEL_GEDRUECKT=1`).
- Updated [pwf_watcher.js](scripts/pwf_watcher.js) (serialized `nextTick` proxy init), [pwf.go](pwf.go), [hfp.go](hfp.go) (`+CIND:`/`+CIEV:`/`RING` state tracking + `HandlePhoneButton` with `700 ms` debounce), and [main.go](main.go) (`-pwf-uid=5000`, `-btn-watch=true`), plus [hfp_test.go](hfp_test.go).
- Fixed Samsung in-band ringtone interaction (`activeSCO=true` while `call=0, callSetup=1`) so `HandlePhoneButton` checks `ringing` before `activeSCO`.
- **Live verified:** Incoming call **Answer (`ATA`)** and active call **Hangup (`AT+CHUP`)** both work cleanly via the steering-wheel Phone button.

---

### 4. Multi-Device Pairing & 2-Phone HFP Multipoint (AA on Phone 1, Calls-Only on Phone 2)
- **Hardware (`TP-Link UB400` / BT 4.0) vs. Software:** BT 4.0 helps with smoother pairing (Secure Simple Pairing `0x0c56`, avoiding `PIN=0000` quirks) and multi-link stability, **but stopping Phone 2 from triggering Android Auto is 100% controlled in `mgu-bt-bridge` software**.
- **Lower stack readiness:** `HCIManager.conns`, `L2CAPManager`, `RFCOMMManager`, and `link_keys.json` already store keys and track channels per ACL handle/BD_ADDR.
- **Required software changes to keep Phone 2 strictly Calls-only (never launching AA):**
  - **Per-device SDP filtering (`sdp.go`):** Inspect the remote ACL handle/BD_ADDR on `L2CAPChannel`; only advertise the Android Auto UUID (`4de17a00-52cb-11e6-bdf4-0800200c9a66`, `aaServiceUUID128`) to the primary AA phone (or when no AA session is active), returning only HFP (`0x111E`) to Phone 2.
  - **Refuse secondary AA Channel 1 (`aa.go`):** Even if Phone 2 opens RFCOMM Channel 1 anyway, suppress `WifiStartRequest` / `WifiInfoResponse` (close/reject Channel 1) when another device already owns AA or Phone 2 is marked calls-only, so it never joins the vehicle Wi-Fi Direct AP or touches `aapd`.
  - **Per-session HFP state (`hfp.go`):** Key SLC handshake state, `+CIND`/`+CIEV`/`RING` tracking, and `HandlePhoneButton` per `*RFCOMMSession` / ACL handle so two phones stay connected for calls concurrently.
  - **Multi-phone paging (`hci.go`):** Update `AutoConnectLoop` to connect up to 2 saved phones instead of stopping at `HasActiveConn()`, prioritizing the primary AA device first.
  - **SCO arbitration (`audio.go`):** Guard `AudioBridge.StartCall` so a ring/notification on Phone 2 does not preempt an active SCO call on Phone 1.

---

### 5. Lingering Android Auto Notification After MGU Switch-Off (Implemented, Ready to Test)
**Observed issue:** After shutting off the car / MGU turning off, the phone's Android Auto notification lingers for ~10–15 minutes until MGU cuts USB power at KL30B sleep (`aapd`/CSR8510 stays alive during pre-sleep, keeping Bluetooth HFP/RFCOMM connected).
**Implemented Fix:**
- Added lightweight SOME/IP watcher ([pwf_watcher.js](scripts/pwf_watcher.js) + [pwf.go](pwf.go)) subscribing to `de.bmw.infrastructure.VehicleCondition` (`VehicleCondition`, instance `1`) using existing OAP interface configs or `/etc/oap/someip/someip-interfaces.json`.
- When PWF enters parked states `1..3` (`PARKEN_BN_NIO=1`, `PARKEN_BN_IO=2`, `STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG=3`) for `-pwf-debounce=2s` (with active-SCO call guard), `HCIManager.SetParked(true)` sends `HCI Disconnect` (`0x0406`, reason `0x13`), disables inquiry/page scan (`Write_Scan_Enable=0x00`), and pauses `AutoConnectLoop`.
- When PWF returns to awake (`WOHNEN=5`, `FAHREN=10`, etc.), `SetParked(false)` re-enables scan (`0x03`) and wakes `AutoConnectLoop` for a fresh paging window.
- **Live Test Update (2026-12-07):** `[PWF] Watcher active` and `[PWF] VehicleCondition -> 5 (WOHNEN)` verified at startup (now running under `-pwf-uid=5000`), while the lingering phone AA notification after car switch-off still reproduced (low priority / parked). When next inspecting MGU logs, check `journalctl -u mgu-bt-bridge` to confirm whether `VehicleCondition` reached `3`/`2` or whether `aapd` Wi-Fi Direct (`172.16.222.97`) holds the AA socket open until pre-sleep ends.
