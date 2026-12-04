<!-- markdownlint-disable MD013 MD033 MD041 -->

<p align="center">
  <img src="assets/social/virtroid-github-social-preview-v4.png" width="720" alt="Virtroid" />
</p>

<h1 align="center">Virtroid</h1>

<p align="center">
  <b>Your Android, kept off your phone</b>
</p>
<p align="center">
  Private Android runtimes in confidential cloud VMs. Your phone is only the controller and the encrypted viewer.
</p>

<div align="center">

  <img alt="Release candidate" src="https://img.shields.io/badge/Status-Release%20Candidate-AFD135?style=for-the-badge&labelColor=131313">
  <img alt="Android 9+" src="https://img.shields.io/badge/Client-Android%209%2B-AFD135?style=for-the-badge&labelColor=131313">
  <img alt="AMD SEV-SNP" src="https://img.shields.io/badge/Runtime-AMD%20SEV--SNP-F4F4F5?style=for-the-badge&labelColor=131313">
  <img alt="Sia storage" src="https://img.shields.io/badge/Storage-Sia-F4F4F5?style=for-the-badge&labelColor=131313">

</div>

<p align="center">
  <a href="https://github.com/mattyperrott/Virtroid/releases/latest"><strong>Download the Android client</strong></a>
</p>

<p align="center">
  <a href="#-the-problem">Problem</a> ·
  <a href="#-the-solution">Solution</a> ·
  <a href="#-get-started">Get started</a> ·
  <a href="#-tech-stack">Stack</a> ·
  <a href="#-security-model">Security</a> ·
  <a href="#-performance">Performance</a> ·
  <a href="#-status">Status</a> ·
  <a href="#-building-from-source">Build</a>
</p>

<br>

https://github.com/user-attachments/assets/02f9720f-3876-4977-bf91-d5424892bd30

<br>

## <img src="https://api.iconify.design/lucide/telescope.svg?color=%23AFD135" width="20" height="20">&nbsp; The Problem
A smartphone carries your whole digital life, and that is exactly the problem. The apps you depend on keep their accounts, messages and files on the device itself, and the device answers to its maker.

<table width="100%">
  <tr>
    <td width="33%" valign="top" align="center">
      <br>
      <h3 align="center"><img src="https://api.iconify.design/lucide/fingerprint.svg?color=%23AFD135" width="18" height="18">&nbsp; On the device</h3>
      <p align="center">Your apps' accounts, messages and files sit on the handset. A forensic extraction at a border, by police, or by anyone with the tools copies all of it.</p>
      <br>
    </td>
    <td width="33%" valign="top" align="center">
      <br>
      <h3 align="center"><img src="https://api.iconify.design/lucide/eye.svg?color=%23AFD135" width="18" height="18">&nbsp; Google everywhere</h3>
      <p align="center">A normal Android phone answers to Google services, and a stock device can't shed them. Going without means giving up the apps you actually use.</p>
      <br>
    </td>
    <td width="33%" valign="top" align="center">
      <br>
      <h3 align="center"><img src="https://api.iconify.design/lucide/radar.svg?color=%23AFD135" width="18" height="18">&nbsp; Fingerprinted</h3>
      <p align="center">Apps read your device IDs, your carrier and your IP; ad-tech and data brokers stitch it into a profile tied to the phone in your pocket.</p>
      <br>
    </td>
  </tr>
</table>

<br>

## <img src="https://api.iconify.design/lucide/cpu.svg?color=%23AFD135" width="20" height="20">&nbsp; The Solution
Virtroid treats it as a **confidential-computing problem**, not a phone problem. Each account gets its own virtual machine, protected by **AMD SEV-SNP**, where Android actually runs. Your phone checks the VM's hardware attestation, then shows its screen and sends your touches and typing. The apps, their accounts, messages and files stay in the runtime, never on the handset.

When a runtime stops, the VM encrypts its data and spreads it across independent **Sia** storage hosts; once the VM is unused, it is deleted. The next start restores the data, on the same VM if it is still there or on a new one. You decide when a runtime starts, how long it keeps running after you close the viewer, which apps it has, and when to reset or delete it.

- **Your apps' data isn't on your phone.** The phone holds the client, its keys and its settings, not your apps' databases and files. A forensic extraction finds the client, not your runtime.
- **It runs only when you need it.** Close the viewer and the runtime keeps going for as long as you choose, 30 minutes to a week, so messaging apps keep receiving. Then Android stops and its data is saved.
- **You verify it before you connect.** Your phone checks AMD's attestation and the VM's software against an offline-signed approval list before it shows anything. The VM image is built reproducibly around its Android build.
- **Storage hosts hold only encrypted shards.** Snapshots are encrypted inside the VM and stored as 30 shards on independent Sia hosts, any 10 of which rebuild the ciphertext. The service can't roll a runtime back to an older snapshot.
- **Apps see the runtime, not your phone.** A generated device persona and the VM's network, or Tor, instead of your handset's identity and IP, and a place of your choosing.
- **No personal details.** An account is a key pair and an identity password: no name, email or phone number. You pay in USDT.
- **No Google.** Runtimes have no Google apps or services. Everyday apps are built in; more come from a verified F-Droid catalogue, or from F-Droid inside the runtime.

### How it works
<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/architecture/virtroid-lifecycle-dark.png">
    <img alt="Runtime lifecycle: create; start on a confidential VM and restore from Sia; verify and use; keep running after closing the viewer; stop and save encrypted data to Sia; destroy the unused VM; start again." src="assets/architecture/virtroid-lifecycle-light.png" width="auto" height="360" />
  </picture>
</p>

1.  **Request:** The phone signs a start request with its Android Keystore key and sends it to the edge. `virtroidd` verifies the signature, the account and its credit.
2.  **Provision:** The provisioner reuses the account's VM, assigns a warm spare, or creates a new SEV-SNP VM on Aleph Cloud in the account's region, and releases its node identity only after verifying the VM's attestation.
3.  **Hand over keys:** The phone checks a fresh attestation report against AMD's certificates and the signed approval list, then seals the runtime's keys, with the newest snapshot generation it has seen, to a key that exists only in the VM's memory.
4.  **Restore:** The VM fetches the latest snapshot from Sia, checks it, decrypts it, and boots Android with a fresh device persona, its chosen place and, if set, Tor on new circuits.
5.  **Stream:** The phone confirms the VM's TLS key is the one bound into its attestation report, then streams over the quicker of the direct and edge routes. Either way it stays end-to-end encrypted.
6.  **Lock down:** Close the viewer and the runtime keeps running for its period. When it ends, Android shuts down, its data is encrypted and saved to Sia, and once the VM is unused it is deleted.

> Saving is the reverse of a start: on stop, the VM encrypts the runtime's `/data` and uploads it to Sia before anything is removed.

<br>

## <img src="https://api.iconify.design/lucide/shield-check.svg?color=%23AFD135" width="20" height="20">&nbsp; Security Model

> [!CAUTION]
> **Virtroid is not an anonymity network.** The control plane and the runtime VM see your phone's IP address, and USDT deposits are public on TRON. Routing a runtime through Tor hides the VM's address from the sites its apps visit; it doesn't hide your phone from Virtroid, because the viewer link stays direct. Use a VPN or Tor on the phone if hiding that connection matters to you.

| **Boundary**         | **Protection**                                                                                             |
| :------------------- | :--------------------------------------------------------------------------------------------------------- |
| **Handset**          | Runtime app data stays remote. The device signing key lives in Android's hardware-backed Keystore, can't be exported, and signs only while the phone is unlocked. Local state can be kept in the app's encrypted vault, behind a PIN or fingerprint. |
| **Data in use**      | SEV-SNP encrypts the VM's memory with a key the host can't get. The phone verifies the VM's attestation and approved image before viewing. |
| **Data in transit**  | The viewer is encrypted between the phone and a proxy inside the VM; the edge and relays see ciphertext. Control requests are signed and replay-protected. |
| **Data at rest**     | Snapshots are encrypted inside the VM with account-derived keys and spread across Sia hosts. The VM's working disk is encrypted with a key made inside it at each boot. Unused VMs and their disks are deleted. |
| **Notifications**    | App name, time and title are encrypted inside the VM for your linked phones; message bodies are left out. The control plane sees ciphertext and refuses readable titles from a confidential VM. |
| **Location**         | A runtime's place and timezone are sealed on the phone for the VM. The control plane stores ciphertext, and runtime logs name neither. |
| **Runtime egress**   | With Tor on, the VM's firewall lets out only what Tor carries (TCP and DNS), even if Tor stops. |

A forensic extraction of the phone finds the client and its local state, not a copy of the runtime. All of this still depends on the phone's own security while it's unlocked and showing a runtime.

**What you still trust:** the image builders and signers (the Android build inside the image can't yet be reproduced byte-for-byte); the provisioner, which holds each VM's node identity and releases it only after attestation; the control plane, which decides placement and sees connection-IP and timing metadata; AMD SEV-SNP and host firmware; the runtime's LineageOS build; and, if you use it, Shield's outside services and Tor's exit relays. A detailed trust list and the full catalogue of controls in place live in [`SECURITY.md`](SECURITY.md) and the sections below.

<br>

## <img src="https://api.iconify.design/lucide/layers.svg?color=%23AFD135" width="20" height="20">&nbsp; Tech Stack
A signed Android client, a Go control plane, confidential runtime VMs, and encrypted Sia storage. The screen-capture server, the ADB and snapshot crypto, and the network protocols are all written or vendored here, not pulled from a black-box SDK.

| **Component**        | **Technology**                                                                                                | **Description**                                                                            |
| :------------------- | :------------------------------------------------------------------------------------------------------------ | :----------------------------------------------------------------------------------------- |
| **Android client**   | <img src="https://skillicons.dev/icons?i=kotlin,androidstudio,gradle" valign="middle" />                      | Identity, wallet, runtime controls, local security, attestation checks, the encrypted viewer, media capture and notifications. Holds no runtime app data. |
| **Control plane**    | <img src="https://skillicons.dev/icons?i=go,postgres" valign="middle" />                                      | `virtroidd`: accounts, policy, billing, placement, sessions, the app catalogue and notification delivery, on PostgreSQL. The edge (HAProxy) is the public API entry point. |
| **Operator console** | <img src="https://skillicons.dev/icons?i=react,ts" valign="middle" />                                         | The Observatory: fleet, runtime VMs, credit runway, payments, Sia and release telemetry, built into each control-plane release. |
| **Runtime VM image** | <img src="https://skillicons.dev/icons?i=nix,linux,docker" valign="middle" />                                 | A reproducible, dm-verity read-only root built with Nix on a hardened 6.18 LTS kernel; `virtnoded`, the viewer proxy, Tor and Docker for the Android container. |
| **Android runtime**  | <img src="https://skillicons.dev/icons?i=android" valign="middle" />                                          | Our own LineageOS 23.2 `user` build (Android 16, no Google) on ReDroid's container patches, with Google's ARM translation added. |
| **Confidential compute** | <img src="https://api.iconify.design/lucide/cpu.svg?color=%23AFD135" width="36" valign="middle" />        | [AMD SEV-SNP](https://www.amd.com/en/developer/sev.html) guests on [Aleph Cloud](https://aleph.cloud), one per account, memory-encrypted and attested before use. |
| **Encrypted storage**| <img src="https://api.iconify.design/lucide/database.svg?color=%23AFD135" width="36" valign="middle" />       | [Sia](https://sia.tech): the indexer `indexd` spreads each encrypted snapshot chunk as 30 shards across independent hosts, any 10 of which rebuild it. |
| **Capture & input**  | <img src="https://raw.githubusercontent.com/Genymobile/scrcpy/refs/heads/master/app/data/scrcpy.png" width="40" valign="middle" /> | [scrcpy](https://github.com/Genymobile/scrcpy)'s capture code, running as Android's `system` user inside the runtime, encoded with x264. |

<br>

## <img src="https://api.iconify.design/lucide/rocket.svg?color=%23AFD135" width="20" height="20">&nbsp; Get Started

### 1. Set up your identity

1. **[Download the Android client](https://github.com/mattyperrott/Virtroid/releases/latest)** and install it on a phone running Android 9 or later. The app offers each new release as an update.
2. **Create your identity.** The app generates your account's key pair and asks for an identity password of at least 14 characters.
3. **Write down your account ID and identity password.** Together they recover your account on another phone. There is no other way back in.
4. **Lock the app (recommended).** In **Privacy & Security**, set an 8-digit PIN, with fingerprint unlock if you like, to keep the app's local state in an encrypted vault.

New accounts get **one runtime and one hour of running time free**.

### 2. Create a runtime

Tap **+** and choose:

| Setting | What it does |
| :--- | :--- |
| **Session Name** | The runtime's name. |
| **Keep running** | How long it keeps running after you close the viewer: 30 minutes to 1 week. |
| **Pre-install apps** | Up to 32 apps from F-Droid, installed when it starts. |
| **Location** | A city from the built-in list, coordinates, or nothing. The runtime takes the place's timezone. |
| **Route through Tor** | Sends the runtime's own traffic through Tor. Slower, and calls, video chat and some sites won't work. |
| **Audio Passthrough** | Plays the runtime's sound on your phone. |
| **Host Physical Camera** | Take photos and short videos with your phone's camera and import them into the runtime. |

### 3. Start it

- **Start Session** prepares a VM, verifies it and opens the viewer. A first start usually takes a minute or two. Starting needs your account key, which your identity password unlocks (or your fingerprint, if you turn that on).
- **Use it like a phone.** Touch, type and listen. The microphone turns on only when an app in the runtime asks for it.
- **Bring files in.** Import a photo, video or file from your phone.
- **Copy and paste across.** While the viewer is in front, what you copy in the runtime lands on your phone's clipboard, and what you copied on your phone is ready to paste in the runtime.
- **Add widgets.** Long-press the runtime's home screen and choose **Widgets** for Shield and Fauxx.
- **Close the viewer** and the runtime keeps running for its **Keep running** period. Messaging apps keep receiving, and your phone can show their notifications: the app name, time and title, encrypted end to end, never the message body.

<details>
<summary><strong>Runtime controls, wallet and pricing, recovery, and privacy settings</strong></summary>

<br>

**Runtime controls** (open a runtime's **Controls**): change its F-Droid **Apps**; the **Keep running when closed** period; **Stop and save now**; its **Location**; **Route through Tor** (applies from the next start); **Restart with New Persona** (save, then restart as a new device with new app device IDs); **Display & Output**; **Console Logs**; **Build Identity** (the device model and Android version it presents); **Factory Reset Runtime** (erase saved data, keep the runtime); and **Wipe & Delete Runtime**.

**Wallet and pricing.** Wallet shows your account's USDT deposit address on TRON (TRC20), your balance and its activity.

| Item | Price |
| :--- | :--- |
| New account | One runtime and one hour of running time, free |
| Running time | **0.25 USDT** per hour |
| Stored data | **0.05 USDT** per GB-month |

Running time counts whenever a runtime runs, including its keep-running period after you close the viewer. When the free hour or your balance runs out, running runtimes are stopped and saved.

**Phones and recovery.** On a new phone, choose **Recover Account** and enter your account ID and identity password; the phone makes its own signing key. In **Account Identity**: **Linked Devices** (revoke phones you no longer have), **Change password** (doesn't touch the account key), **Unlock with fingerprint**, and **Delete Account**.

**Privacy settings** (in **Privacy & Security**): **Block Screen Capture**, **Close Viewer When Idle**, **Auto-clear Clipboard**, **Require unlock on app resume**, **Auto-lock Timer**, **Force Clear Local Cache Now**, and **What the operator can see**.

</details>

<br>

## <img src="https://api.iconify.design/lucide/building-2.svg?color=%23AFD135" width="20" height="20">&nbsp; Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/architecture/virtroid-target-dark.png">
    <img alt="Virtroid architecture: the phone sends signed requests through the edge; virtroidd checks credit; the provisioner prepares an account-dedicated SEV-SNP VM and releases its node key only after attestation; the phone verifies the VM and streams from it; encrypted snapshots move through the indexer to independent Sia hosts." src="assets/architecture/virtroid-target-light.png" width="auto" height="400" />
  </picture>
</p>

| Component | Where | What it does |
| :--- | :--- | :--- |
| **Android client** | Your phone | Identity, wallet, runtime controls, local security, attestation checks, the encrypted viewer, media capture and notifications. Holds no runtime app data. |
| **Edge (HAProxy)** | Control plane | The public HTTPS and API entry point, the fallback streaming path, and the Sia indexer's app API. |
| **`virtroidd`** | Control plane | Accounts, devices, policy, billing, placement, runtimes, capabilities, sessions, the app catalogue, notification delivery and the Observatory. |
| **PostgreSQL** | Control plane | Authoritative account, billing and lifecycle state. |
| **Provisioner** | Control plane | Creates each account's SEV-SNP VM on Aleph Cloud, verifies its attestation before releasing its secrets, keeps warm spares and deletes unused VMs. |
| **Payments service** | Control plane | The only holder of the deposit wallet's seed. Credits deposits, then sweeps and swaps them within caps. |
| **Sia indexer (`indexd`)** | Control plane | Gives each account its own Sia keys and pays storage hosts in Siacoin. Sees opaque storage metadata. |
| **Runtime VM** | Aleph Cloud, one per account | An SEV-SNP guest booting a measured image: `virtnoded`, the viewer encryption proxy, Tor, and a container for each runtime's Android. |
| **Android** | Runtime VM | Our own LineageOS 23.2 build (Android 16, no Google), with Google's ARM translation added. F-Droid, everyday apps, Shield and Fauxx built in. |
| **Sia network** | Independent hosts | Stores encrypted snapshot chunks as 30 shards, any 10 of which rebuild them. |

Deeper detail on the runtime VM image, snapshots and storage, what apps in a runtime see, the viewer and media path, Shield, Fauxx and payments is kept in the repository docs linked from the [Repository map](#-repository-map).

<br>

## <img src="https://api.iconify.design/lucide/gauge.svg?color=%23AFD135" width="20" height="20">&nbsp; Performance
How responsive the viewer feels depends mostly on the round trip between your phone and the VM.

| Factor | Effect |
| :--- | :--- |
| **Distance** | Every touch travels to the VM and the new picture travels back: a full round trip. A distant VM can add about a quarter of a second; a VM in your region brings that down to tens of milliseconds. |
| **Video** | Encoding in the VM and decoding on the phone add about 1–2 frames (30–60 ms at 30 fps). The x264 encoder keeps still text sharp and, in our tests, sent 30–55% less data than Android's own. |
| **Transport** | TLS over TCP with BBR and small buffers; a lost packet can hold up later data for a round trip, so the phone takes the edge's route when that beats a slow or lossy direct one. |
| **Rendering** | The confidential VMs have no GPU, so Android renders on the CPU. Heavy apps and animations can drop frames. |

From **Bangkok**, the round trip to a Europe VM is about **230 ms**. A Singapore server would bring that to about **30–50 ms**, but there is no South-East Asia region yet.

Measured on the live deployment:

| Measurement | Result |
| :--- | :--- |
| Attestation and unlocking of a new VM, once its host has the image | 30–90 seconds |
| Restore onto a new VM | Android running 27 seconds after the start began; viewer open about 1 minute 40 seconds after the VM was created |
| Saving a real runtime's 590 MB snapshot to Sia | About 30 seconds |

<br>

## <img src="https://api.iconify.design/lucide/activity.svg?color=%23AFD135" width="20" height="20">&nbsp; Status
_Updated 4 December 2026._

- [x] **Identity and recovery:** sign-up, device signing, linked phones, password changes, fingerprint unlock, account deletion and recovery on a replacement phone
- [x] **Confidential runtime VMs:** image 34; per-account SEV-SNP VMs on Aleph Cloud in Europe, created on demand and deleted 30 minutes after last use
- [x] **Our own Android:** LineageOS 23.2 (Android 16) with October 2026's security patch, our keys, no Google, in a container without `--privileged`
- [x] **Attestation and signed images:** every VM checked against AMD's root and the offline-signed image list
- [x] **Encrypted Sia storage:** 50 storage contracts on Sia mainnet
- [x] **Runtime lifecycle:** create, start, stop, restore onto a new VM, keep running when closed, new personas, factory reset, deletion and lost-snapshot handling
- [x] **Remote viewer:** encrypted control, clipboard, audio, on-demand microphone, photo and file import, pinned-TLS streaming over the quicker route
- [x] **Notifications:** metadata only, encrypted inside the VM, delivered while the phone is locked
- [x] **Location and Tor:** a sealed place per runtime, and Tor egress with a kill switch and `.onion` addresses
- [x] **Apps:** about 4,400 F-Droid apps from the signed index, plus everyday apps and F-Droid built in
- [x] **Shield:** a widget and deposit address that moves ETH, USDC and USDT into Privacy Pools v2 on Ethereum — _not yet proven with real funds_
- [x] **Fauxx:** decoy activity against ad-tech profiling, with a one-row widget
- [x] **Wallet and billing, treasury, operator console, control-plane hardening and nightly database backups**
- [ ] **Hardening the Android image:** a user namespace per runtime, `hardened_malloc`, locked unprivileged BPF, and removing names that give the runtime away
- [ ] **Open ARM translation:** trial Digitalis in place of Google's closed translator
- [ ] **Tetragon in runtime VMs** and **off-host security logs**
- [ ] **QUIC** for faster reconnects and smoother network changes (unscheduled)

> [!WARNING]
> **Active development.** Security properties, interfaces, schemas and deployment procedures may change. Before using Virtroid for high-risk or production-sensitive work, review the source, the deployed configuration, the threat model, the recovery design, runtime-host trust and storage limits yourself.

<br>

## <img src="https://api.iconify.design/lucide/folder-tree.svg?color=%23AFD135" width="20" height="20">&nbsp; Repository Map

| Path | What's there |
| :--- | :--- |
| [`android-client/`](android-client/) | The Android client, the runtime agent, Shield, scrcpy integration, tests and release signing gates. |
| [`operator-console/`](operator-console/) | The Observatory, a React operator console built into each control-plane release. |
| [`backend/cmd/`](backend/cmd/) | Entry points: control plane, node agent, provisioner, payments, measurement signing, administration, viewer encryption and sensors. |
| [`backend/internal/`](backend/internal/) | Identity, policy, billing, persistence, lifecycle, app catalogue, Sia, TRON, security and operator API logic. |
| [`deploy/vps/`](deploy/vps/) | Reproducible control-plane deployment, hardening, HAProxy, Falco, Suricata, the Sia indexer, payments and release tooling. |
| [`deploy/aleph/`](deploy/aleph/) | The confidential runtime VM image, its kernel, boot tests and the provisioning guide. |
| [`deploy/provisioner/`](deploy/provisioner/) | The provisioner's image, with `virtroid-provisioner` and Aleph's `aleph` CLI. |
| [`deploy/aosp/`](deploy/aosp/) | Our own Android image: the LineageOS build, device tree, patches, Fauxx's build and plan. |
| [`assets/`](assets/) | Diagram images and their Archify sources. |
| [`third_party/`](third_party/) | Vendored source to review (the scrcpy server, ReDroid's container patches ported to LineageOS), with provenance and upstream notices. |
| [`.github/workflows/`](.github/workflows/) | CI: backend, Android, deployment and runtime-image checks, and code scanning. |

<br>

## <img src="https://api.iconify.design/lucide/hammer.svg?color=%23AFD135" width="20" height="20">&nbsp; Building from Source

### Requirements

| Component | Requirements |
| :--- | :--- |
| **Backend** | Go **1.27.3** or later; PostgreSQL **18** for integration tests |
| **Android client** | JDK **17** and the Android SDK with **compile SDK 36** |
| **Operator console** | Node.js and npm |
| **Runtime VM image** | Nix on Linux with `/dev/kvm` |
| **Our Android image** | A Linux build host with about 32 GB of RAM (64 GB is comfortable) and 300 GB of disk |

**Backend**
```bash
cd backend
go build ./cmd/...
go test -p 1 ./...
```
Database tests run only when **`VIRTROID_TEST_DATABASE_URL`** points to an empty PostgreSQL database; otherwise they're skipped. Keep **`-p 1`**: the test packages share the database schema.

**Android client**
```bash
cd android-client
./gradlew :app:testDebugUnitTest :app:lintDebug :app:assembleDebug
```
Debug builds use the **production control plane** unless you set **`VIRTROID_DEBUG_CONTROL_PLANE_URL`**. Release builds need Virtroid's maintainer-held release signing key; Gradle refuses a release build if the key is missing, the control plane isn't HTTPS, or the manifest fails its security checks.

**Operator console**
```bash
cd operator-console
npm ci
npm run build
```

Images and deployment are covered by the guides in [`deploy/aleph/README.md`](deploy/aleph/README.md), [`deploy/aosp/README.md`](deploy/aosp/README.md), [`android-client/shield/README.md`](android-client/shield/README.md), [`deploy/aosp/apps/fauxx/README.md`](deploy/aosp/apps/fauxx/README.md), [`deploy/vps/README.md`](deploy/vps/README.md), [`deploy/vps/indexd.md`](deploy/vps/indexd.md) and [`deploy/vps/payments.md`](deploy/vps/payments.md).

<br>

## <img src="https://api.iconify.design/lucide/heart-handshake.svg?color=%23AFD135" width="20" height="20">&nbsp; Acknowledgements
- [LineageOS](https://lineageos.org) and [ReDroid](https://github.com/remote-android/redroid-doc): the runtime's de-Googled Android and its container patches
- [scrcpy](https://github.com/Genymobile/scrcpy): the screen-capture server that runs inside each runtime
- [Sia](https://sia.tech): encrypted, host-independent snapshot storage
- [Aleph Cloud](https://aleph.cloud): the SEV-SNP confidential VMs runtimes boot on
- [F-Droid](https://f-droid.org): the verified, signature-checked app catalogue
- [0xbow Privacy Pools v2](https://0xbow.io): the pools [Shield](android-client/shield/README.md) moves funds through
- [Fauxx](https://github.com/digital-grease/fauxx): the decoy-activity engine behind the Fauxx widget
- [GrapheneOS](https://grapheneos.org): the bundled PDF Viewer, and `hardened_malloc` on the hardening roadmap

Contributing: read [CONTRIBUTING.md](CONTRIBUTING.md), follow the [code of conduct](CODE_OF_CONDUCT.md), and report vulnerabilities privately as the [security policy](SECURITY.md) describes. Accessibility reports are welcome — see [ACCESSIBILITY.md](ACCESSIBILITY.md).

Virtroid's own code is source-available under the **Apache License 2.0 with the Commons Clause**, which restricts selling it, including as a paid hosted service. Third-party parts keep their own licences, and Shield is GPL-3.0-or-later. See [LICENSING.md](LICENSING.md).

<br>

<div align="center">

[![GitHub](https://img.shields.io/badge/GitHub-181717?style=flat&logo=github&logoColor=white)](https://github.com/mattyperrott/Virtroid)
[![Download](https://img.shields.io/badge/Download-AFD135?style=flat&logo=android&logoColor=131313&labelColor=131313)](https://github.com/mattyperrott/Virtroid/releases/latest)
[![License](https://img.shields.io/badge/License-Apache%202.0%20%2B%20Commons%20Clause-F4F4F5?style=flat&labelColor=131313)](LICENSING.md)

</div>

<p align="center">
  <img src="android-client/app/src/main/res/mipmap-xxxhdpi/ic_launcher.png" width="96" alt="Virtroid logo">
</p>

<p align="center">
  <sub>Your Android, kept off your phone.</sub>
</p>
