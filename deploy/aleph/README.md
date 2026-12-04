# Confidential runtime VMs on Aleph Cloud

Each account in a provisioned region gets its own AMD SEV-SNP virtual machine
on Aleph Cloud. Its memory is encrypted by the CPU, everything it boots is
measured, and the phone checks the VM's attestation before it streams. This
directory builds what the VMs boot (`nix/`). The provisioner
(`backend/cmd/virtroid-provisioner`) creates and deletes them.

> [!WARNING]
> Running as a pilot: VMs boot on Aleph's SEV-SNP hosts in the `snp-eu` region,
> and phones stream from them after checking their attestation against the
> signed measurement list (step 6). App releases before 0.3.7 do not carry the
> signing key and refuse these VMs.

## What a VM boots

Everything below is part of the SEV-SNP launch measurement, so a phone that
accepts the measurement has checked all of it:

- **Firmware and kernel.** Aleph's measured OVMF and a 6.18 LTS guest kernel
  built from Aleph's minimal option list, plus what Docker and Android need
  (binder, overlayfs, netfilter, DMA-BUF heaps and more, following AOSP's
  android-base.config), EROFS and configfs-tsm (`kernel-virtroid.fragment`).
- **Initrd** (`nix/init-virtroid.sh`, adapted from Aleph's). It holds the root
  disk's dm-verity root hash, so the measurement covers the root too. It
  verifies the root, starts Aleph's attestation agent in owner-auth mode, and
  waits for the provisioner's secrets.
- **Read-only root** (`nix/rootfs.nix`), a zstd-compressed EROFS image built
  reproducibly by Nix, about 720 MiB with its hash tree. It contains:
  - Docker's daemon, containerd and runc (without nixpkgs' image-building
    extras), cryptsetup, nftables, adb and Tor;
  - `virtnoded` and its viewer encryption tool;
  - the Android runtime image, loaded at boot and never pulled;
  - the pinned apps.

  There is no SSH, login shell, package manager or compiler. Given the same
  Android image, runtime agent and settings, anyone can rebuild it from this
  repository and get the same root hash; the Android build itself isn't
  reproducible byte for byte ([Build host](../aosp/README.md#build-host)).

Writable state lives only in memory and on the VM's own data disk, which the
VM encrypts with a key only it and the provisioner hold. The VM's kernel has
device-mapper built in and can't load modules at all, so its initrd
(`nix/initrd.nix`, adapted from Aleph's) carries none.

## How a VM comes up

1. A user in a provisioned region starts a runtime. `virtroidd` finds no node
   for them, so it claims a warm spare or records a VM request. The app is told
   the server is being prepared and retries.
2. The provisioner runs `aleph instance create` with our runtime, the root
   image, a per-VM data disk, and a compute node from the region's list.
3. The VM boots, verifies its root against the measured hash, and waits.
4. The provisioner runs `aleph instance unlock`. The CLI verifies the VM's
   SEV-SNP report (AMD signature chain, launch measurement, policy) over
   attested TLS, and only then sends the VM's node id and key, region and
   control plane URL. Only the provisioner's address, measured on the
   kernel command line, can inject them. The node key is approved in the
   control plane at the same moment.
5. `/sbin/init` (`nix/vm-init.sh`) does the rest:
   - encrypts the data disk with a key it makes from `/dev/urandom` at each
     boot, which never leaves the VM;
   - allows only ports 8443 (attestation agent) and 9443 (node) inbound,
     and keeps runtimes off the node's private port (8090), which nothing in
     a runtime needs;
   - starts Tor, and sends everything from a Tor runtime's bridge to Tor's
     TransPort and DNSPort while forwarding none of it (see Egress below);
   - loads the Android image;
   - starts Docker and `virtnoded` with `NODE_SNP_ATTESTATION=required`.
6. `virtnoded` gets an SNP report that binds its TLS key, adds AMD's
   certificates, and heartbeats. The VM is ready.
7. On each session the phone verifies that bundle itself: AMD root built into
   the app, an approved measurement, no debug policy, the TLS key it pins, and
   the viewer key signed by that TLS key. It refuses to connect otherwise.

## Egress

Each runtime has its own bridge network. A runtime's owner picks where its
traffic leaves the VM:

- **Direct** (the default): through the VM's own address, as before.
- **Tor**: `virtnoded` names the runtime's bridge `vrt-<hash>` and adds it to
  the firewall's `tor_bridges` set before the bridge exists. The firewall then
  redirects its DNS to Tor's DNSPort and its TCP to Tor's TransPort, accepts
  nothing else from it, and forwards none of it, so UDP and IPv6 never leave
  and nothing goes out directly, even if Tor is down. Each runtime gets its own
  circuits (`IsolateClientAddr`), and the node asks Tor for new ones whenever a
  Tor runtime starts. A node without Tor refuses to start a Tor runtime.
  `.onion` names resolve to addresses in `10.192.0.0/10` that Tor maps to
  the onion service (`AutomapHostsOnResolve`), so apps such as SimpleX can
  use onion hosts. DNS-over-TLS (port 853) is dropped, so Android's lookups
  fall back to plain DNS, which Tor answers.

The phone's viewer link is unaffected in both modes: it reaches `virtnoded`
on the VM's public address and never crosses a runtime bridge.

## What is trusted

| Party | Can it read or change a user's runtime? |
| :--- | :--- |
| The Aleph host operator | No, provided its firmware is not older than the approved list's minimum (an unpatched host could break SEV-SNP; see FABRICKED, AMD-SB-3034). Memory is encrypted by SEV-SNP. The root is verified against the measurement, and the data disk is encrypted with a key made inside the VM. |
| Aleph's network | No. It only relays signed messages and public images. |
| The Virtroid VPS | It cannot change what a VM runs: the root, kernel and initrd are measured, and phones only accept measurements on a list signed with your offline key. It holds each VM's node key, which identifies the node to the control plane, but never the data disk's key or a runtime's keys. |

The data disk uses plain dm-crypt with `aes-xts-plain64` and a key made at
each boot. That protects confidentiality, and nothing written in one boot can
be read or replayed in the next, but not integrity within a boot: a host can
corrupt blocks or return their earlier contents, though it cannot read them or
choose what they decrypt to. Full integrity (dm-integrity) would slow every
write and every boot.

## One-time setup

You need the VPS, a funded Aleph wallet, and a disposable x86_64 Linux machine
with Nix for builds (a small Aleph VM works).

1. **Provisioner account.** On the VPS, build the provisioner image and create
   its Aleph account inside the container. The key never leaves the VPS.
   ```bash
   sudo bash /opt/virtroid-source/deploy/vps/build-provisioner-image.sh
   ```
   Put the two printed lines in `deploy/vps/.env`. Create these secret files,
   root-owned, group `PROVISIONER_SECRET_GID`, mode 0440:
   - `/etc/virtroid/secrets/aleph-password`: the keystore password;
   - `/etc/virtroid/secrets/provisioner-key`: a base64 PKCS#8 P-256 key, e.g.
     `openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -outform DER | base64 -w0`;
   - `/etc/virtroid/secrets/luks-passphrase`: any printable value. The root is
     no longer encrypted, but the Aleph CLI's unlock step still expects one.

   Create the account with the same env files and profile as `deploy.sh`:
   ```bash
   docker compose --profile provisioner run --rm --entrypoint aleph provisioner account create virtroid-provisioner --encrypted
   ```
   Its address is measured into every VM, so keep it for good, and back up the
   `virtroid_provisioner-state` volume.

   Pay for its VMs in one of two ways:
   - **Permission.** In the Aleph console's Permissions page, let the
     provisioner's address act for your wallet with INSTANCE and STORE only
     (deleting follows from INSTANCE). Set `ALEPH_OWNER_ADDRESS` to your wallet.
     There is no amount cap, so keep the balance modest; `PROVISIONER_MAX_VMS`
     caps how many VMs exist.
   - **Transfer.** `aleph credit transfer --to <provisioner address> --amount
     <credits> --expiration <date>` from your wallet. Only that amount is
     exposed, and anything unspent returns after the expiry.

2. **Build.** Copy `nix/assets-example` and fill it in:
   - `node.env`: the VPS's `CONTROL_PLANE_CALLBACK_PUBLIC_KEY_B64` and runtime
     agent hash;
   - `apks/`: the VPS's `/srv/virtroid/apks` without `cache/`;
   - the Android image: `runtime-image.json` pins a registry image by digest,
     or put our own build in `runtime-image.tar`. Runtimes use our LineageOS
     build with Google's ARM translation added, so ARM-only apps such as
     SimpleX run; `sudo deploy/aleph/build-runtime-image.sh OUT BASE_TAR` adds
     it to the build and writes `runtime-image.tar` and
     `runtime-image.json` (whose `androidRelease` the personas claim).

   Refresh the satellite orbits built into the node, from which each
   runtime's GPS sky is drawn (`deploy/aosp/gnss-feed.md`), and commit them:
   they drift from the real sky by a few degrees a month.
   ```bash
   deploy/aleph/refresh-gnss-orbits.py
   ```

   Then, on the builder:
   ```bash
   deploy/aleph/build-image.sh /path/to/assets out
   ```

   Before publishing, boot it on the builder (it needs `/dev/kvm`):
   ```bash
   deploy/aleph/test/boot-test.sh out
   deploy/aleph/test/initrd-test.sh out
   ```
   `boot-test.sh` runs the root's real boot script with test secrets, then
   starts an Android runtime and its viewer with virtnoded's limits, mounts and
   arguments, and passes once Android boots and the viewer listens. It also
   checks that an image offering arm64 can run it, and with
   `BOOT_TEST_APKS=DIR` installs those APKs (SimpleX's ARM build, say) and
   requires each app to keep running. With our own Android image,
   `BOOT_TEST_GNSS_PROBE=APK` adds the location check: the node itself starts
   a runtime from a stand-in control plane with a sealed region, and an app
   in it must see GPS fixes there (`deploy/aosp/gnss-feed.md`).
   `initrd-test.sh` boots the measured initrd itself, with a stand-in for the
   attestation agent, and passes when virtnoded starts and stops for want of
   SEV-SNP. With `BOOT_TEST_DEBUG=1`, a failed `boot-test.sh` VM stays up and
   `test/vmsh 'command'` runs commands in it.

3. **Publish.** Upload the runtime bundle, its manifest and the root image with
   the provisioner's account, following the printed steps. Add
   `--on-behalf-of <your wallet>` when paying by permission. The manifest's
   item hash is `ALEPH_RUNTIME`, and the root image's is `ALEPH_IMAGE`.

4. **Compute nodes.** Pick compute nodes per region from `aleph node list`.
   Each node's `/about/capability` must list `sev_snp`. Set
   `PROVISIONER_REGION_CRNS`, e.g. `snp-eu=<hash>@Genoa,<hash>@Turin`, naming
   each node's EPYC generation. Milan nodes are refused: their attestation
   can be forged.

5. **Control plane.** In `.env`:
   - `PROVISIONER_PUBLIC_KEY`: the public half of the provisioner key, from
     `virtroid-admin public-key`;
   - `PROVISIONED_REGIONS=snp-eu`. New accounts start in the first region
     listed; move older accounts with `virtroid-admin set-account-region`;
   - `PROVISIONER_MAX_VMS`: your spending cap;
   - optionally `PROVISIONER_TRIAL_MAX_VMS`, what free trials may spend (see
     [Cost](#cost));
   - optionally `PROVISIONER_WARM_SPARES=1`;
   - `RUNTIME_ANDROID_VERSION`: the Android `ALEPH_RUNTIME`/`ALEPH_IMAGE` run
     (`android-16` from image 16, `android-14` before). Change it together
     with them when a new image changes Android; virtroidd then labels every
     runtime with it.

   Add `provisioner` to `VIRTROID_PROFILES` and redeploy.

6. **First VM and the approved list.** Start a new account's runtime, or
   move an existing account to the region first
   (`virtroid-admin set-account-region --account <id> --region snp-eu`). Watch `deploy.sh logs provisioner`. Once the VM is up,
   read the launch measurements the CLI recorded in its INSTANCE message
   (`aleph message get <item hash> --json`, under
   `content.environment.trusted_execution.measurements`).

   Phones only accept images on a list signed with your offline release key:
   - Once: `virtroid-measurements keygen --out measurement-signing.key` on a
     machine you keep offline, or a key you store offline. Put the printed
     public key in `android-client/app/src/main/res/raw/measurement_signing_keys`
     and release the app once.
   - For each new image, and at least every 60 days: `virtroid-measurements
     sign --key measurement-signing.key --serial <higher than last>
     --measurement <hex> ... --min-tcb Genoa=bootloader=12,tee=0,snp=28,microcode=88
     --out snp-measurements.json`. Copy that file to the VPS and set
     `SNP_MEASUREMENTS_FILE` to its path, and put the same file in
     `android-client/app/src/main/res/raw/snp_measurement_list` for the next
     app release.

   A list expires (`--valid-for`, 60 days by default) so that a server cannot
   keep serving one that still approves a revoked image: phones refuse an
   expired list and, with no current one, refuse confidential VMs until a new
   list is published. Sign the next list well before then. `--min-tcb` sets,
   per AMD product, the oldest host firmware phones accept, checked against
   the chip's AMD certificate; SNP firmware 28 on Genoa carries AMD's fix for
   FABRICKED (AMD-SB-3034). A product without a minimum is refused, and Milan
   is always refused.

   Phones fetch the list when they meet an image they don't know yet, check
   your signature, and never go back to a lower serial or to one older than
   the list built into the app. To revoke an image, sign a new list without
   it. Until a list is published, phones refuse these VMs, by design.

## Cost

A 2 vCPU, 4 GiB confidential VM is 2 Aleph compute units: about $0.057 an
hour, or $41 a month while it exists, plus storage. Aleph refuses a new VM unless
the paying account holds a day of everything it pays for plus the new VM; see
[Running short of Aleph credits](../vps/payments.md#running-short-of-aleph-credits).
VMs are deleted after
`PROVISIONER_RETIRE_AFTER` (default 2 h) once their account has no runtime on
them, and `PROVISIONER_MAX_VMS` caps how many exist at once. A ready VM whose
node has sent no heartbeat for `PROVISIONER_NODE_SILENT_AFTER` (default 1 h,
0 turns it off) is deleted too, unless most ready VMs went quiet at once.

Accounts cost nothing to make, so free trials can't use all of that.
`PROVISIONER_TRIAL_MAX_VMS` (default 10, at most a quarter of
`PROVISIONER_MAX_VMS`, 0 closes them) is how many VMs they may hold, which keeps
the rest for paying accounts, and `PROVISIONER_TRIAL_VMS_PER_SOURCE_HOUR`
(default 3, 0 turns it off) is how many new ones one address may ask for in an
hour, across all its accounts. Past either, a trial is asked to try again, or to
deposit: deposits that reach the paid minimum (10 USDT by default) and leave a
balance that can start a runtime move an account out of the trials at once.
A paid account is charged for its VM's time; see
[Charging](../vps/payments.md#charging).

What counts is the balance, not that a deposit was once made. A paid account
whose balance can't start a runtime (ten minutes of VM time) isn't
paying for a VM it asks for, which wiping or deleting an empty runtime does
without spending anything. Its VM comes from the trials' share and under the
same limit per address, and counts there for as long as the balance stays that
low. The console's trial VM count includes them. Once the balance is used up,
the VM is retired as soon as nothing of the account still needs it.

Wiping or deleting a runtime that holds data needs its account's VM too, and
can't be left waiting behind new trials. It may hold as many VMs again, and the
limit per address doesn't apply. So free trials cost at most
2 × `PROVISIONER_TRIAL_MAX_VMS` VMs: about $1.14 an hour with the default.

## Known gaps

- A VM keeps its secrets only in memory, so after a restart its initrd waits
  for them again. The provisioner notices because the attestation agent
  presents a new TLS key on every boot: it attests the VM again and injects
  the same secrets. The data disk's key is made inside the VM at each boot, so
  a restart starts from an empty disk: running runtimes lose changes since
  their last save, and saved snapshots (on Sia) are untouched. A VM that
  restarts more than three times after being unlocked, before its node ever
  comes up, is failing to boot and is retired.
- With `NODE_BLOB_STORE_KIND=local-disk`, runtime snapshots stay on the VM's
  data disk, so a retired VM's data is gone and VMs with a runtime on them are
  never retired automatically. Images built with `sia-indexd` keep snapshots
  on Sia instead ([`deploy/vps/indexd.md`](../vps/indexd.md)): a stopped
  runtime then holds no VM, and its next start restores it on whichever VM
  the account gets.
- Unprivileged BPF is off until the VM reboots
  (`kernel.unprivileged_bpf_disabled` 1, set by `vm-init.sh`), and the kernel
  is locked down in confidentiality mode from boot
  (`kernel-virtroid.fragment`). Our Android image's BPF loader and netd
  accept the lock. Stock ReDroid's sets the value to 0 and reboots Android if it can't,
  so stock images no longer boot in a runtime VM. The VPS is still set up
  for stock images, so there unprivileged BPF stays on host-wide
  (`deploy/vps/sysctl-virtroid-hardening.conf`).
- Tetragon (intrusion detection) and the custom AOSP image are next; the first
  build uses the stock ReDroid 14 image the VPS runs today.
