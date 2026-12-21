# `mgu-bt-bridge`

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE) [![Buy Me A Coffee](https://img.shields.io/badge/Buy%20Me%20a%20Coffee-ffdd00?style=flat&logo=buy-me-a-coffee&logoColor=black)](https://buymeacoffee.com/softchef)

Userspace USB Bluetooth Classic stack (`usbfs`) in Go for **BMW MGU iDrive 7 (`x86_64`)** units (`G20`, `G30`, `G05`, `G06`, `G07`, `G11`, `G12`, `F90`, etc.) with failed internal Bluetooth (`BCM89359` / `wicome` `/dev/ttyS1`), restoring **Wireless Android Auto**, **Full-Duplex Phone Call Audio (HFP SCO <-> BMW `AudioManager` / `SmartX`)**, and **Steering-Wheel Phone Button** support using an inexpensive **CSR8510 (`0a12:0001`, e.g. TP-Link UB400)** or **Realtek RTL8761B / RTL8761BU (`2357:0604` TP-Link UB500/UB5A, `0bda:8771`)** USB Bluetooth dongle.

> [!CAUTION]
> **Hardware / Risk Disclaimer:** This project runs completely in userspace without modifying `wicome` or `pss_iuk.cfg`. However, Wireless Android Auto also requires bypassing `aapd`'s `Idle` projection gate on your MGU, and modifying system partitions (`mount -o remount,rw /`) carries inherent risk. Never run `systemctl stop/restart aapd` or `wicome` at runtime on an active unit (it triggers a `nodestatemanager` watchdog reboot).

---

## When You Need This (Symptoms & Case Background)

In the rare event of a built-in Bluetooth radio failure on certain 2020–2021 BMW iDrive 7 MGU units—which may otherwise require a complete head-unit hardware replacement—`mgu-bt-bridge` provides an economical workaround for running Wireless Android Auto and hands-free telephone call integration using an inexpensive USB Bluetooth dongle.

**Typical failure progression (observed on a 2021 G30 MGU):**
* **Progressive dropouts with zero fault codes:** Starts as intermittent Bluetooth disconnections during Android Auto that briefly recover on their own, then stops connecting completely. Neither the iDrive dashboard nor **BimmerLink** / standard diagnostics show Bluetooth fault codes (sometimes presenting only as *"Bluetooth version no longer compatible"* or silent pairing failure).
* **Antenna swaps & dealer software resets do not fix it:** Replacing the Bluetooth antenna, reseating head-unit connectors, or having a BMW service center perform a full software reset to factory defaults fails to restore Bluetooth—often leading to a recommendation for an expensive full MGU head-unit replacement.
* **Wi-Fi still works normally:** Because the internal Broadcom combo chip (`BCM89359` / `BCM89342` family) handles both Bluetooth and Wi-Fi on separate host interfaces, **Wi-Fi Direct / Miracast screen mirroring (with audio)** keeps working while the Bluetooth UART (`/dev/ttyS1`) is unresponsive.

* **Affected Head Units:** BMW iDrive 7 **MGU** (`x86_64`, `G20`, `G30`, `G05`, `G06`, `G07`, `G11`, `G12`, `F90`, etc.).
* **No MMI box required:** Keeps the OEM 12.3" display, iDrive rotary controller, touchscreen, steering-wheel answer/hangup, and car microphone/speaker routing intact.

## Architecture

```mermaid
flowchart LR
    Phone["Android Phone"] <-->|"ACL / HFP / eSCO RF"| Dongle["USB BT Dongle (CSR8510 or RTL8761BU)"]
    Dongle <-->|"usbfs (/dev/bus/usb)"| Bridge["mgu-bt-bridge in Go (HCI / L2CAP / SDP / RFCOMM)"]
    Bridge -->|"WifiStartRequest + WifiInfoResponse"| Phone
    Phone <-->|"Wi-Fi Direct (5 GHz) TCP :7612"| AAPD["aapd / Cinemo Projection"]
    Bridge <-->|"ISO SCO Audio <-> 24 kHz PCM"| SmartX["SmartX ALSA + AudioManager (291 -> 1024)"]
    SOMEIP["BMW SOME/IP (uid=5000): VehicleCondition & SteeringWheelPushButton"] -->|"Park / Answer / Hangup"| Bridge
```

---

## What `mgu-bt-bridge` Implements
When the internal Broadcom BCM89359 UART Bluetooth transceiver stops responding, factory Wireless Android Auto and Bluetooth hands-free calling fail even though Wi-Fi (`brcmfmac`), `aapd`, `AudioManager`, and `SmartXbar` still run normally.

`mgu-bt-bridge` attaches directly to a **CSR8510** or **Realtek RTL8761B/RTL8761BU** USB dongle via `/dev/bus/usb` (`usbfs`) and implements:
- **HCI / ACL / Link Keys & Firmware Loader** ([hci.go](hci.go), [rtl.go](rtl.go)): Auto-detects CSR8510 or Realtek controllers (`0x005d`), uploads Realtek epatch firmware (`0xfc6d` / `0xfc20`) in userspace when booting in ROM mode, handles legacy PIN `0000` or SSP pairing + persistent link keys (`link_keys.json`), windowed auto-connect paging, and PWF park disconnect.
- **L2CAP, SDP & RFCOMM** ([l2cap.go](l2cap.go), [sdp.go](sdp.go), [rfcomm.go](rfcomm.go)): Advertises **HFP Hands-Free (`0x111E`, Ch 2)** and **Android Auto Wireless (`4de17a00-52cb-11e6-bdf4-0800200c9a66`, Ch 1)**.
- **Android Auto Wi-Fi Handoff** ([aa.go](aa.go)): Handles `WifiStartRequest` / `WifiInfoRequest` / `WifiInfoResponse` to point Android Auto at `aapd` (`172.16.222.97:7612`) over MGU Wi-Fi Direct, dynamically reading `P2PDevice.SsidPostfix`/`Passphrase` from `/var/lib/connman/settings` and `p2p-wlan0-0` MAC from sysfs on each handshake (unless explicitly overridden).
- **Full-Duplex Call Audio** ([audio.go](audio.go), [usb.go](usb.go), [am_helper.js](scripts/am_helper.js), [am_alsa_bridge.py](scripts/am_alsa_bridge.py)):
  - Claims USB Interface `1` isochronous SCO (`0x83`/`0x03`, auto `alt 2` `17 B/ms` for CVSD; `alt 3`/`4`/`5` up to `49 B/ms` for RTL8761BU eSCO & wideband `mSBC`).
  - Connects `AudioManager` (`0xB020`) via `/usr/bin/node` + `/usr/lib/someip.node` (`uid=13006`) using **`eSimCallSource` (`291`) -> `MediaSink_Front` (`1024`)** (`Telephony Supersede`, pauses FM/DAB Radio during calls and leaves `aapd`'s Gemini/Assistant SmartX devices isolated).
  - Bridges `16 kHz` wideband **mSBC** (`+BCS: 2`, transparent `0x0003` HCI voice, [msbc.go](msbc.go) + 23-tap polyphase FIR `dsp.go`) or `8 kHz` **CVSD** (`+BCS: 1` fallback on legacy adapters) <-> `24 kHz` mono `smartx:eSimCallSource_CF_24_MONO` / `smartx:eSimCallSink_CF_24_MONO`.
- **BMW SOME/IP Integration** ([pwf.go](pwf.go), [pwf_watcher.js](scripts/pwf_watcher.js), [hfp.go](hfp.go)):
  - Subscribes as `uid=5000` to `SteeringWheelPushButton` (`0xb505`, `statusTelephoneButton`) to answer incoming calls (`ATA`)—including with in-band ringtone SCO—and hang up active/outgoing calls (`AT+CHUP`). When `TEL` is pressed during Android Auto projection and `HmiMain3D` briefly opens the native mobile-devices popup (`visibleContext 20660`), reclaims projection via `AndroidAutoProjectedManager.requestProjectedUi` (`0xfb73`).
  - Subscribes to `HMIContext.currentICWidget` (`HMI_CID`) and atomically publishes BC stalk changes to `/dev/shm/mgu-bc-state.json` so `gear_overlay` (`v1.1.0+`) can cycle right-hand cluster BC cards natively via the steering-wheel/stalk BC button.
  - Subscribes to `VehicleCondition` (`0x1531`) to cleanly disconnect active ACL links and disable scan when parked (`PARKEN` / `STANDFUNKTIONEN`), failing open if unavailable.

---

## Hardware Requirements
- **Head Unit:** BMW MGU iDrive 7 (`x86_64` Apollo Lake Linux) with root SSH access.
- **Bluetooth Dongle (Auto-detected):**
  - **CSR8510 (`0a12:0001`)**, e.g. **TP-Link UB400 (CSR8510 A10, BT 4.0)** — plug-and-play from internal ROM (no external firmware file needed).
  - **Realtek RTL8761B / RTL8761BU** (`2357:0604` **TP-Link UB500/UB5A**, `0bda:8771`, `0b05:190e` **ASUS USB-BT500**, etc.) — live-verified on MGU with `type=2` eSCO (`alt 3`, `72 B` USB SCO framing) + SSP; boots in ROM mode (`0x8761`) and loads the Realtek epatch firmware from disk (see deployment step below).
  - *Note:* Older `Rev=1.34` BT 2.0 CSR dongles force `type=0` narrowband CVSD (`8 kHz`); BT 4.0+ hardware (`CSR8510 A10` or `RTL8761BU`) supports eSCO (`linkType=2`) cleanly ([enhancement-plan.md](enhancement-plan.md)).
- **Android Auto Projection Gate:** Stock `/usr/bin/aapd` remains in `Idle` without native `devicemanager` BT events; deploy a patched `/var/opt/hdshare/aapd_test` binary (`Idle` checks at `0x1650d8` and `0x164fa8` NOPed -> `90 90`, firmware-version dependent) via a `systemd` override rather than overwriting `/usr/bin/aapd`.

---

## Build & Test

Requires Go 1.21+:

```sh
# Cross-compile for MGU (x86_64 Linux)
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o mgu-bt-bridge .

# Run unit tests (on Linux host or WSL)
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -v ./...
```

---

## MGU Deployment

### Initial Setup (Manual Deployment)

1. **Copy the binary** to `/var/opt/mgu-bt-bridge/`:
   ```sh
   scp mgu-bt-bridge root@<MGU_IP>:/var/opt/mgu-bt-bridge/mgu-bt-bridge
   ```
   *(Realtek RTL8761B/BU adapters only)* Also copy `rtl8761bu_fw.bin` (from `linux-firmware`) or `rtl8761b_mp_chip_bt40_fw_asic_rom_patch_new.dat` (from Windows `C:\Windows\System32\DriverStore\FileRepository\rtkfilter.inf_*\`) to `/var/opt/mgu-bt-bridge/`, or pass `-rtl-fw /path/to/fw`:
   ```sh
   scp rtl8761b_mp_chip_bt40_fw_asic_rom_patch_new.dat root@<MGU_IP>:/var/opt/mgu-bt-bridge/
   ```
2. **Install [mgu-bt-bridge.service](mgu-bt-bridge.service)** (mounts `/` read-write briefly, then remounts read-only):
   ```sh
   mount -o remount,rw / && \
   cp mgu-bt-bridge.service /etc/systemd/system/mgu-bt-bridge.service && \
   chmod 755 /var/opt/mgu-bt-bridge/mgu-bt-bridge && \
   systemctl daemon-reload && \
   systemctl enable --now mgu-bt-bridge && \
   mount -o remount,ro /
   ```
   The unit runs `mgu-bt-bridge` with no hardcoded vehicle flags and default `info` logging (major events only). Add `-v` (`debug`) or `-log-level=trace` temporarily when troubleshooting.
3. **View live logs:**
   ```sh
   journalctl -u mgu-bt-bridge -f
   ```

### Over-the-Air Updates via MGU Store (`openringlabs/m-apps`)

Once the unit has initial setup in place (`aapd` patch, `mgu-python`, and any Realtek firmware in `/var/opt/mgu-bt-bridge/`), **`mgu-bt-bridge` is packaged in [openringlabs/m-apps](https://github.com/openringlabs/m-apps)** (`tools/mgu-bt-bridge/`, `mgu-repo.json`) for subsequent OTA upgrades from **MGU Store**:

1. In **MGU Store** → **Settings** → **Sources** → **Add source**, add **`openringlabs/m-apps`** (`main` branch).
2. Remove the manual `/etc/systemd/system/mgu-bt-bridge.service` (keeping `/var/opt/mgu-bt-bridge/link_keys.json` and any `.dat`/`.bin` Realtek firmware) and install **MGU BT Bridge** (`mgu-bt-bridge`) from MGU Store (`mgu-store` installs under `/var/opt/mgu-bt-bridge/current/` and auto-resolves `mgu-python`).
3. Paired Bluetooth keys (`/var/opt/mgu-bt-bridge/link_keys.json`) and Realtek firmware sit outside `current/` and persist across future OTA updates. (`CSR8510` adapters need no external firmware file.)

> [!NOTE]
> **Automatic Wi-Fi & BT Configuration:** With default `auto` flags, `mgu-bt-bridge` reads `-name`, `-ssid`, and `-psk` from `/var/lib/connman/settings` (`[P2P]`) and `-bssid` from `/sys/class/net/p2p-wlan0-0/address` on each Android Auto handshake—so passphrase changes are picked up automatically without restarting or editing the service file. Passing explicit values in `/etc/systemd/system/mgu-bt-bridge.service` overrides auto-discovery.

> [!NOTE]
> **USB Dongle Crash-Loop Protection & Hot-Replug Recovery:** With `-usb-poll=5s` (default), `mgu-bt-bridge` waits cleanly in-process if the USB Bluetooth adapter is absent at boot or unplugged at runtime instead of exiting repeatedly every 5 s (which would trip `systemd`'s 20-start failure lockout / OTA rollback). Re-inserting the dongle automatically reloads firmware (if Realtek), re-initializes HCI/L2CAP/SDP/RFCOMM, and resumes operation.

---

## Sentinel USB Log Exporter

`mgu-bt-bridge` includes a lightweight 5-second background watcher ([logexport.go](logexport.go), `-log-export-poll=5s`) that lets you collect diagnostic logs onto a USB flash drive without SSH access:

- **USB Sentinel Trigger:** Plug in any mounted USB drive (`vfat`/`exfat`/`ntfs`/`ext2–4`) containing an empty marker file named **`MGU_EXPORT_LOGS`** or **`MGU_EXPORT_LOGS.txt`** in its root folder. Once per USB insertion, the exporter temporarily remounts read-only mounts as `rw` if needed, exports logs to `mgu_logs_YYYYMMDD_HHMMSS/`, syncs, and restores `ro`.
- **On-Demand IPC Trigger:** Any local app (e.g. an export button in an OAP app) or shell session can create `/dev/shm/mgu-log-export.req`; status JSON is written to `/dev/shm/mgu-log-export.status`.
- **Exported Contents:** `mgu-bt-bridge.log`, `cluster-render.journal.log`, `store_services.log` (`mgu-updater`, `mgu-deploy`, `mgu-render`, `mgu-uplink`, `iteriodev-drplay`, `iteriodev-driverec-rx`), `bmw_internal_services.log` (`aapd`, `carplay`, `devicemanager`, `wicome`, `HmiMain3D`, `oapcontroller`, `connman`, `mdnsd`, `vsomeipd`), `system_errors.log`, `dmesg.log`, `system_snapshot.txt`, `/var/opt/cluster-render/log/cluster-render.log`, `/tmp/mgu-updater.log*`, `/var/opt/public/oap/*/data/*.log*`, and `EXPORT_SUMMARY.txt`.

---

## Key CLI Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-vid` / `-pid` | `auto` / `auto` | USB VID/PID hex, or `auto` for CSR8510 / Realtek RTL8761B(U) |
| `-usb-poll` | `5s` | In-process poll interval waiting for USB adapter / hot-replug (`0` = exit immediately on error) |
| `-log-export-poll` | `5s` | Poll interval for USB `MGU_EXPORT_LOGS(.txt)` sentinel markers & `/dev/shm/mgu-log-export.req` (`0` = disabled) |
| `-rtl-fw` / `-rtl-cfg` | empty (auto-search) | Optional explicit path to Realtek epatch firmware & config TLV |
| `-name` | `auto` | Bluetooth Classic advertised device name (`auto` reads `P2PDevice.PeerName` from `/var/lib/connman/settings`, fallback `BMW MGU`) |
| `-ssid` / `-psk` / `-bssid` | `auto` | Vehicle Wi-Fi Direct AP credentials handed to Android Auto (`auto` reads `/var/lib/connman/settings` + `p2p-wlan0-0` dynamically on each handshake) |
| `-ip` / `-port` | `172.16.222.97` / `7612` | MGU `aapd` listening endpoint |
| `-keys` | `/var/opt/mgu-bt-bridge/link_keys.json` | Persistent Bluetooth link key store |
| `-sco-audio` | `true` | Bridge HFP SCO calls to MGU `AudioManager` / `SmartX` |
| `-sco-alt` / `-sco-tx-len` | `0` / `0` (auto) | Interface `1` ISO altsetting & outgoing SCO payload bytes (`alt 2`/`48 B` for CSR8510; `alt 3`/`4`/`5` & `60 B` mSBC or `72 B` CVSD for RTL8761BU) |
| `-wbs` | `true` | Enable HFP Wideband Speech (`mSBC` `16 kHz` HD Voice via `AT+BAC=1,2`) when supported by USB controller |
| `-hfp-nrec` | `false` | Keep phone-side HFP EC/NR enabled (`false` sends `AT+NREC=0` after SLC so only car ECNR runs) |
| `-am-source` / `-am-sink` | `291` / `1024` | `eSimCallSource` -> `MediaSink_Front` (`274` = `AndroidAutoVoice`) |
| `-am-play-dev` / `-am-cap-dev` | `smartx:eSimCallSource_CF_24_MONO` / `smartx:eSimCallSink_CF_24_MONO` | SmartX 24 kHz mono ALSA playback/capture devices |
| `-pwf-watch` / `-btn-watch` | `true` / `true` | Monitor `VehicleCondition` (PWF), steering-wheel Phone button, and `HMIContext.currentICWidget` BC stalk state |
| `-tel-snapback` | `true` | Snap back to Android Auto via `AndroidAutoProjectedManager.requestProjectedUi` after steering-wheel `TEL` opens native popup |
| `-aa-min-pwf` | `7` | Minimum `VehicleCondition` state to start Android Auto without key sensor (`7`=PAD/ignition, `5`=WOHNEN, `0`=disabled) |
| `-aa-key-gate` | `true` | Allow Android Auto during `WOHNEN` (`5`) when `Vehicle2.statusKeySearch` confirms key fob inside cabin |
| `-pwf-uid` | `5000` | UID/GID for SOME/IP watcher (`5000` permits `0x1531`, `0xb519`, `0xb505`, `0xb508`, `0xb038`, `0xfb73`) |
| `-log-level` / `-v` | `info` / `false` | Log verbosity: `error`, `warn`, `info` (major lifecycle events only), `debug` (state/stats/init), `trace` (raw TX/RX/hex/AT); `-v` is shorthand for `-log-level=debug` |

---

## Rollback

To disable and remove the `mgu-bt-bridge` systemd service on the MGU:
```sh
mount -o remount,rw / && systemctl disable --now mgu-bt-bridge && rm -f /etc/systemd/system/mgu-bt-bridge.service && systemctl daemon-reload && mount -o remount,ro /
```

---

## Roadmap

See [enhancement-plan.md](enhancement-plan.md) for active roadmap items:
- 2-phone HFP multipoint with per-device SDP/RFCOMM filtering (so Phone 2 stays Calls-only without triggering AA)
- Per-dongle `link_keys.json` keying (`local BD_ADDR` + `phone BD_ADDR`) and post-park `aapd` Wi-Fi Direct teardown checks across PWF transitions

---

## Why Kernel Modules & Native `wicome` Were Not Feasible
* **Out-of-tree kernel modules (`btusb.ko`, `bluetooth.ko`, `/dev/vhci`):** The MGU kernel (`4.14.198-apl`) omits BlueZ, `CONFIG_BT_VHCI`, and USB Bluetooth drivers, and strictly enforces cryptographic module signing (`CONFIG_MODULE_SIG_FORCE=y`), so loading unsigned `.ko` modules fails with `Required key not available` (`-ENOKEY`).
* **Native `wicome` stack (`USB_IA` / PTY H4 bridge):** Although `/etc/wicome/ConfigGen_USB_BT_Options.ini` references `Bluetooth.HCI_TRAN = USB_IA`, inspection of `libpal_bt.so` and `libbssservice.so` shows USB/SDIO HCI transports are unimplemented/stubbed, restarting `wicome` triggers `nodestatemanager` watchdog reboots (~18s), and `AlsaRoutingAdapters` exclusively holds `aplmgu` hardware PCM devices (`pcmC0D0p..pcmC0D3c`) expecting I2S audio from the dead internal chip rather than USB isochronous audio.

---

## Related Projects, Support & License
* **[openringlabs/picow-aa-trigger](https://github.com/openringlabs/picow-aa-trigger)** — Lightweight Raspberry Pi Pico W (`RP2040`) Bluetooth Wireless Android Auto trigger firmware (no USB host / call audio routing needed; works with DIY Linux/Raspberry Pi head units or any Wi-Fi Android Auto receiver).
* **Support:** If `mgu-bt-bridge` saved you an expensive MGU head-unit replacement, you can [buy me a coffee](https://buymeacoffee.com/softchef).
* **License:** [MIT](LICENSE)
