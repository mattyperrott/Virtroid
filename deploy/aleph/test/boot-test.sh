#!/bin/bash
# Boots a built runtime VM image under QEMU/KVM (no SEV) on its own kernel and
# verified root, runs its real /sbin/init (vm-init.sh) with test secrets, then
# starts an Android runtime container and its viewer the way virtnoded does.
# Needs an x86_64 Linux host with /dev/kvm, Nix, cpio and openssl.
#
#   deploy/aleph/test/boot-test.sh IMAGE_DIR     (IMAGE_DIR from build-image.sh)
#
# Prints "boot-test: PASS" and exits 0 when Android boots and the viewer
# listens. Test-only changes, all in a tmpfs overlay over the verified root:
# virtnoded runs with NODE_SNP_ATTESTATION=off and no reachable control plane.
#   BOOT_TEST_DEBUG=1   keep a failed VM up with a shell on ttyS1 (see vmsh)
#   BOOT_TEST_KEEP=1    keep a passing VM up too, to inspect the runtime
#   BOOT_TEST_SED=EXPR  sed expression applied to the overlay copy of /sbin/init
#   BOOT_TEST_DIR       work directory (default /var/tmp/virtroid-boot-test)
#   BOOT_TEST_VCPUS=N   the VM's vCPUs (default 2, as the provisioner's VMs)
#   BOOT_TEST_APKS=DIR  install every APK in DIR; each app must start and keep
#                       running (for ARM-only apps such as SimpleX's)
#   BOOT_TEST_UPGRADE_FROM=TAR  an older runtime image (docker save): boot it on
#                       fresh data with the APKs installed, then boot this
#                       image on that data, as a saved runtime's first start
#                       on a new Android version does
#   BOOT_TEST_RUNTIME_IMAGE=TAR  a runtime image (docker save) to test in
#                       place of the one built into IMAGE_DIR, so a new
#                       Android build is tested without rebuilding the VM
#                       image. Only the image's own runtime is measured: a
#                       pass with this tests Android, not the release.
#   BOOT_TEST_NODE=BINARY  a virtnoded to run in place of IMAGE_DIR's, so a
#                       node change is tested without rebuilding the VM image
#                       (CGO_ENABLED=0 GOOS=linux go build ./cmd/virtnoded).
#   BOOT_TEST_WRAPPER=BINARY  likewise a virtroid-runtime-wrapper, Docker's
#                       runtime for runtimes in a user namespace (CGO_ENABLED=0
#                       GOOS=linux go build ./cmd/virtroid-runtime-wrapper).
#                       Like the runtime image, only the image's own is
#                       measured: a pass with this tests the node, not the
#                       release.
#   BOOT_TEST_GNSS_PROBE=APK  the location check (deploy/aosp/gnss-feed.md),
#                       for an image with Virtroid's GNSS HAL: a stand-in
#                       control plane (backend/cmd/standin-control-plane)
#                       gives the node a runtime with a sealed region, the
#                       node starts it, and the probe app
#                       (deploy/aosp/test/gnss-probe) must get GPS fixes at
#                       the place with the satellites used in them, then at a
#                       new place, then none without a region. Then the node
#                       stops the runtime, saving links in its data, and
#                       starts it again with them restored, and a runtime
#                       whose container is killed comes back with its
#                       unsaved data. Before that, viewer prepares signed as
#                       the control plane signs them: a second one reuses
#                       the idle viewer server, and after that server is
#                       killed the next one starts a fresh server that
#                       streams.
set -euo pipefail

img="$(cd "${1:?usage: boot-test.sh IMAGE_DIR}" && pwd)"
repo="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)"
flake="git+file://${repo}?dir=deploy/aleph/nix"
work="${BOOT_TEST_DIR:-/var/tmp/virtroid-boot-test}"
rm -rf "$work"
mkdir -p "$work/initrd"
cd "$work"

zcat "$img/runtime/initrd" | (cd initrd && cpio -idm --quiet)
if [ -n "${BOOT_TEST_APKS:-}" ]; then
  mkdir -p initrd/apks
  cp "$BOOT_TEST_APKS"/*.apk initrd/apks/
fi
# Extra disks follow the root (vda) and data (vdb) in this order.
extra_disks=()
runtime_disk=""
older_disk=""
next_disk=c
if [ -n "${BOOT_TEST_RUNTIME_IMAGE:-}" ]; then
  extra_disks+=(-drive "file=$(readlink -f "$BOOT_TEST_RUNTIME_IMAGE"),format=raw,if=virtio,readonly=on")
  runtime_disk=/dev/vd$next_disk
  next_disk=d
fi
if [ -n "${BOOT_TEST_UPGRADE_FROM:-}" ]; then
  extra_disks+=(-drive "file=$(readlink -f "$BOOT_TEST_UPGRADE_FROM"),format=raw,if=virtio,readonly=on")
  older_disk=/dev/vd$next_disk
fi
roothash=$(cat "$img/root/roothash")
offset=$(cat "$img/root/hash-offset")
node_key=$(openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 2>/dev/null |
  openssl pkcs8 -topk8 -nocrypt -outform DER | base64 -w0)

# BOOT_TEST_NODE runs on the image's root in place of its virtnoded; with a
# runtime image under test, the node runs that image, by its tag.
[ -z "${BOOT_TEST_NODE:-}" ] || cp "$BOOT_TEST_NODE" initrd/virtnoded-under-test
[ -z "${BOOT_TEST_WRAPPER:-}" ] || cp "$BOOT_TEST_WRAPPER" initrd/wrapper-under-test
node_env="NODE_SNP_ATTESTATION=off"
if [ -n "${BOOT_TEST_RUNTIME_IMAGE:-}" ]; then
  runtime_tag=$(tar -xOf "$BOOT_TEST_RUNTIME_IMAGE" manifest.json | sed -n 's/.*"RepoTags":\["\([^"]*\)".*/\1/p')
  [ -n "$runtime_tag" ] || { echo "boot-test: no tag in $BOOT_TEST_RUNTIME_IMAGE" >&2; exit 1; }
  node_env="$node_env NODE_RUNTIME_IMAGE=$runtime_tag"
fi
# The location check's stand-in control plane, on this host, which the VM
# reaches at QEMU's 10.0.2.2. Without the check the node has none.
control_plane=https://control.invalid
location_runtime=0b0c7e57-6e55-4c1a-9a1e-10ca7e0b0057
location_container=virtroid-0b0c7e576e554c1a
standin=""
if [ -n "${BOOT_TEST_GNSS_PROBE:-}" ]; then
  cp "$BOOT_TEST_GNSS_PROBE" initrd/gnss-probe.apk
  # The stand-in signs viewer prepares as the control plane does, with a key
  # the node trusts only in this test.
  callback_key=$(openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 2>/dev/null |
    openssl pkcs8 -topk8 -nocrypt -outform DER | base64 -w0)
  callback_public=$(base64 -d <<<"$callback_key" | openssl pkey -inform DER -pubout -outform DER | base64 -w0)
  node_env="$node_env CONTROL_PLANE_CALLBACK_PUBLIC_KEY_B64=$callback_public"
  go=$(nix --extra-experimental-features 'nix-command flakes' build --no-link --print-out-paths \
    "$flake#go")/bin/go
  (cd "$repo/backend" && GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=0 GOCACHE="$work/go-cache" GOPATH="$work/go" \
    "$go" build -o "$work/standin" ./cmd/standin-control-plane)
  "$work/standin" -listen 127.0.0.1:18580 -node-key "$node_key" -node-id smoke-node \
    -runtime "$location_runtime" -image "${runtime_tag:-image}" -callback-key "$callback_key" >"$work/standin.log" 2>&1 &
  standin=$!
  trap 'kill "$standin" 2>/dev/null' EXIT
  control_plane=http://10.0.2.2:18580
fi

cat > initrd/init <<EOF
#!/bin/busybox sh
B=/bin/busybox
export PATH=/bin
\$B mkdir -p /proc /sys /dev /mnt /tmp
\$B mount -t proc proc /proc
\$B mount -t sysfs sys /sys
\$B mount -t devtmpfs dev /dev
# With BOOT_TEST_DEBUG=1 a failed run stays up with a shell on ttyS1 (see vmsh).
fail() {
  echo "boot-test: FAIL \$*"
  [ -n "${BOOT_TEST_DEBUG:-}" ] || \$B poweroff -f
  echo "boot-test: debug shell on ttyS1"
  while true; do \$B sh </dev/ttyS1 >/dev/ttyS1 2>&1; done
}
\$B grep -qw device-mapper /proc/misc || fail "no device-mapper in the kernel"
\$B mkdir -p /dev/mapper /run/cryptsetup
\$B mknod /dev/mapper/control c 10 236 2>/dev/null
\$B ip link set lo up
\$B ip link set eth0 up
\$B ip addr add 10.0.2.15/24 dev eth0
\$B ip route add default via 10.0.2.2

/bin/veritysetup open /dev/vda virtroid-root /dev/vda $roothash --hash-offset=$offset || fail "verity"
\$B mkdir -p /mnt/lower /mnt/ov /mnt/root
\$B mount -t erofs -o ro,nodev /dev/mapper/virtroid-root /mnt/lower || fail "mount root"
\$B mount -t tmpfs tmpfs /mnt/ov
\$B mkdir -p /mnt/ov/u /mnt/ov/w
\$B mount -t overlay overlay -o lowerdir=/mnt/lower,upperdir=/mnt/ov/u,workdir=/mnt/ov/w /mnt/root || fail "overlay"

# Test-only edits to the overlay copy of /sbin/init, from BOOT_TEST_SED.
[ -n "${BOOT_TEST_SED:-}" ] && \$B sed -i "${BOOT_TEST_SED:-}" /mnt/root/sbin/init
real=\$(\$B readlink /mnt/lower/bin/virtnoded)
if [ -f /virtnoded-under-test ]; then
  \$B cp /virtnoded-under-test /mnt/root/bin/virtnoded-under-test
  \$B chmod 755 /mnt/root/bin/virtnoded-under-test
  real=/bin/virtnoded-under-test
fi
\$B rm /mnt/root/bin/virtnoded
if [ -f /wrapper-under-test ]; then
  \$B rm /mnt/root/bin/virtroid-runtime-wrapper
  \$B cp /wrapper-under-test /mnt/root/bin/virtroid-runtime-wrapper
  \$B chmod 755 /mnt/root/bin/virtroid-runtime-wrapper
fi
printf '#!/bin/bash\n%s %s >/run/virtnoded.log 2>&1 &\nexec sleep infinity\n' '$node_env' "\$real" > /mnt/root/bin/virtnoded
\$B chmod 755 /mnt/root/bin/virtnoded

S=/mnt/root/tmp/secrets
\$B mkdir -p \$S
printf %s smoke-node > \$S/virtroid_node_id
printf %s '$node_key' > \$S/virtroid_node_key
printf %s snp-eu > \$S/virtroid_region
printf %s '$control_plane' > \$S/virtroid_control_plane
if [ -d /apks ]; then
  \$B mkdir -p /mnt/root/tmp/apks
  \$B cp /apks/*.apk /mnt/root/tmp/apks/
fi
[ -f /gnss-probe.apk ] && \$B cp /gnss-probe.apk /mnt/root/tmp/gnss-probe.apk
\$B mount -t proc proc /mnt/root/proc
\$B mount -t sysfs sys /mnt/root/sys
\$B mount -o bind /dev /mnt/root/dev
echo "nameserver 10.0.2.3" > /mnt/root/etc/resolv.conf

. /mnt/root/etc/virtroid/runtime.env
echo "boot-test: starting /sbin/init"
# As the measured initrd does: move the root over / and enter it.
cd /mnt/root
\$B mount --move . / || fail "move the root over /"
\$B chroot . /sbin/init &
init_pid=\$!
cd /
echo \$init_pid > /guest.pid

C() { \$B env -i HOME=/run/root PATH=/bin TMPDIR=/run/tmp \$B chroot /proc/\$init_pid/root "\$@"; }
# Memory of the VM and of the runtime's cgroup, read from sysfs and procfs only,
# so it cannot block behind a stuck process.
memory() {
  echo "boot-test: memory (\$1): \$(C /bin/bash -c 'grep -E "^(MemTotal|MemAvailable):" /proc/meminfo | tr -s " " | tr "\n" " "')"
  C /bin/bash -c 'for d in /sys/fs/cgroup/docker/*/; do echo "boot-test:   runtime cgroup current=\$(( \$(cat \$d/memory.current) >> 20 ))MiB max=\$(cat \$d/memory.max) \$(grep -E "^(anon|file) " \$d/memory.stat | tr "\n" " ") events: \$(tr "\n" " " < \$d/memory.events)"; done' 2>/dev/null
}
for i in \$(\$B seq 1 300); do
  kill -0 \$init_pid 2>/dev/null || fail "/sbin/init exited"
  # The init script starts virtnoded right after loading the image; its log
  # appearing means the node has started.
  C /bin/docker image inspect "\$NODE_RUNTIME_IMAGE" >/dev/null 2>&1 && C /bin/test -e /run/virtnoded.log && break
  \$B sleep 2
done
C /bin/docker image inspect "\$NODE_RUNTIME_IMAGE" >/dev/null 2>&1 || fail "runtime image never loaded"
echo "boot-test: docker up, image loaded"
under_test=""
if [ -n "$runtime_disk" ]; then
  under_test=\$(C /bin/docker load -i $runtime_disk | \$B sed -n 's/^Loaded image: //p' | \$B head -1)
  [ -n "\$under_test" ] || fail "could not load the runtime image under test"
  echo "boot-test: testing \$under_test, not the VM image's own runtime"
  NODE_RUNTIME_IMAGE=\$under_test
fi
\$B sleep 5
echo "boot-test: --- nft ruleset (virtroid) ---"
C /bin/nft list table inet virtroid
echo "boot-test: --- binderfs ---"
\$B ls /dev/binderfs
echo "boot-test: loop devices: \$(\$B ls /dev | \$B grep -c '^loop[0-9]')"
echo "boot-test: --- docker info ---"
C /bin/docker info 2>&1 | \$B grep -iE "storage driver|cgroup|warning|iptables|firewall"
echo "boot-test: --- virtnoded log ---"
C /bin/cat /run/virtnoded.log | \$B tail -15

echo "boot-test: --- node assets ---"
A=/srv/virtroid/assets
# virtnoded writes these just after it starts.
for i in \$(\$B seq 1 30); do
  C /bin/bash -c "cd \$A && test -s scrcpy-server.jar && test -s virtroid-viewercrypt && test -s virtroid-viewer.sh && test -s virtroid-viewer.rc" 2>/dev/null && break
  \$B sleep 2
done
C /bin/ls -la \$A
for f in scrcpy-server.jar virtroid-viewercrypt virtroid-viewer.sh virtroid-viewer.rc; do
  C /bin/test -s \$A/\$f || fail "virtnoded did not write \$A/\$f"
done
C /bin/mkdir -p /srv/virtroid/runtimes/smoke/data /srv/virtroid/runtimes/smoke/gnss
# As virtnoded does (adb_key.go): the VM's adb key is the only one a
# runtime's adbd accepts, which a user build's adbd requires.
authorize_adb() {
  C /bin/mkdir -p \$1/misc/adb
  C /bin/cp /run/root/.android/adbkey.pub \$1/misc/adb/adb_keys || fail "authorize the adb key in \$1"
  C /bin/chown 1000:9998 \$1/misc
  C /bin/chown -R 1000:2000 \$1/misc/adb
  C /bin/chmod 1771 \$1/misc
  C /bin/chmod 2750 \$1/misc/adb
  C /bin/chmod 0640 \$1/misc/adb/adb_keys
}
C /bin/adb start-server >/dev/null 2>&1 || fail "start the adb server"
authorize_adb /srv/virtroid/runtimes/smoke/data
echo "boot-test: starting a runtime container as virtnoded does (limits, mounts, arguments)"
. /mnt/lower/etc/virtroid/node.env 2>/dev/null || true
[ -z "\$under_test" ] || NODE_RUNTIME_IMAGE=\$under_test
# How virtnoded confines a runtime (backend/cmd/virtnoded/runtime_container.go
# and runtime_userns.go, whose tests check these match): an image labelled
# unprivileged-1 gets only these capabilities and the devices Android uses,
# its own cgroups and this seccomp profile; one labelled userns-1 the same
# without loop devices, in a user namespace the wrapper runtime makes, with
# its APEX set and BPF filesystem named and its services' limits; any other
# image runs --privileged.
runtime_caps="CHOWN DAC_OVERRIDE DAC_READ_SEARCH FOWNER FSETID KILL SETGID SETUID SETPCAP SETFCAP NET_BIND_SERVICE NET_RAW NET_ADMIN SYS_CHROOT MKNOD AUDIT_WRITE SYS_ADMIN SYS_RESOURCE SYS_NICE SYS_PTRACE IPC_LOCK SYS_BOOT WAKE_ALARM BLOCK_SUSPEND BPF PERFMON"
C /bin/bash -c 'cat > /run/runtime-seccomp.json' <<'SECCOMP'
{"architectures":["SCMP_ARCH_X86_64","SCMP_ARCH_X86","SCMP_ARCH_X32"],"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"action":"SCMP_ACT_ERRNO","args":[{"index":1,"op":"SCMP_CMP_MASKED_EQ","value":4294967295,"valueTwo":2147768445}],"errnoRet":1,"names":["ioctl"]},{"action":"SCMP_ACT_ERRNO","errnoRet":1,"names":["open_by_handle_at"]},{"action":"SCMP_ACT_ERRNO","errnoRet":1,"names":["kexec_load","kexec_file_load","init_module","finit_module","delete_module"]},{"action":"SCMP_ACT_ERRNO","errnoRet":1,"names":["settimeofday","clock_settime","clock_settime64","clock_adjtime","clock_adjtime64","stime"]},{"action":"SCMP_ACT_ERRNO","errnoRet":1,"names":["swapon","swapoff","acct","iopl","ioperm","syslog"]},{"action":"SCMP_ACT_ERRNO","errnoRet":1,"names":["perf_event_open"]}]}
SECCOMP
# profile IMAGE: the container profile IMAGE's label names.
profile() {
  C /bin/docker image inspect -f '{{index .Config.Labels "io.virtroid.container-profile"}}' "\$1" 2>/dev/null
}
# confine IMAGE NAME [PROFILE]: virtnoded's docker run options for runtime
# NAME of IMAGE (as PROFILE, if given), quoted for eval.
confine() {
  prof=\${3:-\$(profile "\$1")}
  if [ "\$prof" != unprivileged-1 ] && [ "\$prof" != userns-1 ]; then
    echo --privileged
    return
  fi
  opts="--cap-drop ALL"
  for c in \$runtime_caps; do opts="\$opts --cap-add \$c"; done
  # In a user namespace apexd binds the APEX payloads the VM premounted: no
  # loop devices.
  loops=""
  [ "\$prof" = userns-1 ] || loops="/dev/loop-control \$(\$B ls /dev | \$B grep '^loop[0-9][0-9]*\$' | \$B sed 's#^#/dev/#')"
  for d in /dev/ashmem /dev/fuse /dev/dma_heap/system /dev/net/tun \$loops; do
    [ -e "\$d" ] && opts="\$opts --device \$d"
  done
  binder=\$(\$B awk '/^Character/ {c = 1} /^Block/ {c = 0} c && \$2 == "binder" {print \$1}' /proc/devices)
  opts="\$opts --device /dev/kmsg:/dev/kmsg:w --device-cgroup-rule 'c \$binder:* rwm' --security-opt seccomp=/run/runtime-seccomp.json --security-opt writable-cgroups=true"
  if [ "\$prof" = userns-1 ]; then
    apex_set=\$(C /bin/virtroid-runtime-wrapper premount-image "\$1" | \$B tail -1)
    opts="\$opts --runtime virtroid-userns --annotation io.virtroid.userns=1 --annotation io.virtroid.apex-set=\$apex_set --annotation io.virtroid.bpffs=\$2 --ulimit memlock=-1:-1 --ulimit nice=40:40 --ulimit rtprio=10:10"
  fi
  echo "\$opts"
}
# prepare IMAGE NAME: what virtnoded does before each start of a runtime in
# a user namespace (runtime_userns.go loadRuntimeBpf): a fresh BPF filesystem
# for NAME, filled by the image's own loaders in a short loading pass outside
# any user namespace, with no network and no data. Nothing for other images.
prepare() {
  [ "\$(profile "\$1")" = userns-1 ] || return 0
  apex_set=\$(C /bin/virtroid-runtime-wrapper premount-image "\$1" | \$B tail -1)
  [ -n "\$apex_set" ] || return 1
  C /bin/virtroid-runtime-wrapper bpf-mount "\$2" || return 1
  C /bin/docker rm -f "\$2-bpfload" >/dev/null 2>&1
  eval "C /bin/docker run -d --name \$2-bpfload \$(confine "\$1" "\$2" unprivileged-1)" \
    --runtime virtroid-userns --annotation io.virtroid.apex-set=\$apex_set --network none \
    "\$1" androidboot.use_memfd=1 androidboot.redroid_gpu_mode=guest androidboot.redroid_width=720 \
    androidboot.redroid_height=1280 androidboot.redroid_dpi=320 >/dev/null || return 1
  loaded=""
  for i in \$(\$B seq 1 90); do
    loaded=\$(C /bin/docker exec "\$2-bpfload" /system/bin/getprop bpf.progs_loaded 2>/dev/null | \$B tr -d '\r')
    [ "\$loaded" = 1 ] && break
    [ "\$(C /bin/docker inspect -f '{{.State.Running}}' "\$2-bpfload" 2>/dev/null)" = true ] || break
    \$B sleep 1
  done
  pid=\$(C /bin/docker inspect -f '{{.State.Pid}}' "\$2-bpfload" 2>/dev/null)
  if [ "\$loaded" != 1 ] || ! C /bin/virtroid-runtime-wrapper bpf-copy /proc/\$pid/root/sys/fs/bpf "\$2"; then
    echo "boot-test: the BPF loading pass for \$2 did not finish"
    C /bin/docker logs "\$2-bpfload" 2>&1 | \$B tail -10
    C /bin/docker rm -f "\$2-bpfload" >/dev/null 2>&1
    return 1
  fi
  C /bin/docker rm -f "\$2-bpfload" >/dev/null
}
smoke_confinement=\$(confine "\$NODE_RUNTIME_IMAGE" smoke)
echo "boot-test: runtime confinement: \$(echo "\$smoke_confinement" | \$B cut -c1-60)..."
# A Tor runtime, set up as virtnoded does: its bridge joins the firewall's Tor
# set before it exists. Nothing from it is forwarded, so Android resolving a
# name below proves its DNS went through Tor.
C /bin/nft add element inet virtroid tor_bridges '{ "vrt-smoke" }' || fail "add the Tor bridge"
C /bin/docker network create -o com.docker.network.bridge.name=vrt-smoke virtroid-guest-smoke >/dev/null || fail "runtime network"
# smoke [ARG...]: the runtime container, with these further arguments to
# Android's init (evaluated again, as the confinement options are).
smoke() {
  prepare "\$NODE_RUNTIME_IMAGE" smoke || return 1
  eval "C /bin/docker run -d --name smoke \$smoke_confinement" --network virtroid-guest-smoke \
    -p 127.0.0.1:15555:5555 \
    --memory \${NODE_RUNTIME_MEMORY_BYTES:-3221225472} --memory-swap \${NODE_RUNTIME_MEMORY_BYTES:-3221225472} \
    --cpus 2 --pids-limit \${NODE_RUNTIME_PIDS_LIMIT:-4096} --shm-size \${NODE_RUNTIME_SHM_BYTES:-268435456} \
    --log-driver local --log-opt max-size=10m --log-opt max-file=3 \
    -v /srv/virtroid/runtimes/smoke/data:/data \
    -v \$A/scrcpy-server.jar:/opt/virtroid/scrcpy-server.jar:ro \
    -v \$A/virtroid-viewercrypt:/opt/virtroid/virtroid-viewercrypt:ro \
    -v \$A/virtroid-viewer.sh:/vendor/bin/virtroid-viewer.sh:ro \
    -v \$A/virtroid-viewer.rc:/vendor/etc/init/virtroid-viewer.rc:ro \
    -v /srv/virtroid/runtimes/smoke/gnss:/opt/virtroid/gnss:ro \
    "\$NODE_RUNTIME_IMAGE" androidboot.use_memfd=1 androidboot.redroid_gpu_mode=guest \
    androidboot.redroid_gpu_node=auto androidboot.redroid_fps=30 androidboot.redroid_width=720 \
    androidboot.redroid_height=1280 androidboot.redroid_dpi=320 "\$@"
}
smoke || fail "docker run"
booted=""
for i in \$(\$B seq 1 90); do
  C /bin/adb connect 127.0.0.1:15555 >/dev/null 2>&1
  booted=\$(C /bin/adb -s 127.0.0.1:15555 shell getprop sys.boot_completed 2>/dev/null | \$B tr -d '\r')
  [ "\$booted" = 1 ] && break
  \$B sleep 4
done
C /bin/docker ps -a
C /bin/docker logs smoke 2>&1 | \$B tail -10
if [ "\$booted" != 1 ]; then
  echo "boot-test: --- android services ---"
  C /bin/docker exec smoke /system/bin/getprop | \$B grep -E "init.svc|boot|bootanim" | \$B head -80
  echo "boot-test: --- crash log ---"
  C /bin/docker exec smoke /system/bin/logcat -d -b crash | \$B tail -60
  echo "boot-test: --- errors ---"
  C /bin/docker exec smoke /system/bin/logcat -d '*:E' | \$B tail -80
  \$B ls /proc/pressure 2>&1
  fail "Android did not finish booting"
fi
memory "Android booted"
# system_server must stay up, not only finish booting once: it is checked
# again after the viewer and app tests, past the first minute's alarms.
system_server=\$(C /bin/docker exec smoke /system/bin/pidof system_server 2>/dev/null | \$B tr -d '\r')
booted_at=\$(\$B date +%s)
echo "boot-test: Android booted: \$(C /bin/adb -s 127.0.0.1:15555 shell getprop ro.build.fingerprint | \$B tr -d '\r')"
echo "boot-test: Android security patch: \$(C /bin/adb -s 127.0.0.1:15555 shell getprop ro.build.version.security_patch | \$B tr -d '\r')"
# The location feed's directory, mounted as virtnoded mounts it: Android sees
# it, and even its root can't write to it (deploy/aosp/gnss-feed.md).
gnss=\$(C /bin/docker exec smoke /system/bin/sh -c 'test -d /opt/virtroid/gnss && echo mounted; touch /opt/virtroid/gnss/w 2>/dev/null && echo writable' 2>/dev/null | \$B tr '\n' ' ')
echo "boot-test: location feed directory: \$gnss"
case "\$gnss" in *writable*) fail "Android can write the location feed directory";; *mounted*) ;; *) fail "the location feed directory is missing in Android";; esac
# Unprivileged, Android reaches none of the VM: its disks and device-mapper
# volumes (the data volume every runtime shares), whose nodes Android's
# ueventd makes but can't open, its kernel log, its clock (setting the time
# it already has), or its sysfs.
if [ "\$smoke_confinement" != --privileged ]; then
  reach=\$(C /bin/docker exec smoke /system/bin/sh -c 'for d in /dev/vd? /dev/dm-? /dev/block/vd? /dev/block/dm-? /dev/mapper/control; do [ -e \$d ] && toybox head -c 1 \$d >/dev/null 2>&1 && echo \$d; done; toybox timeout 3 toybox head -c 1 /dev/kmsg >/dev/null 2>&1 && echo kernel-log; date -s "\$(date "+%Y-%m-%d %H:%M:%S")" >/dev/null 2>&1 && echo clock; grep -q " /sys sysfs rw" /proc/mounts && echo sysfs' 2>/dev/null | \$B tr '\n' ' ')
  echo "boot-test: unprivileged runtime reaches: \${reach:-none of the VM}"
  [ -z "\$reach" ] || fail "an unprivileged runtime reaches the VM: \$reach"
fi
# The VM kernel's hardening (kernel-virtroid.fragment, vm-init.sh): lockdown
# from boot, and unprivileged BPF off until reboot, which Android's loader
# accepts (deploy/aosp/patches/packages/modules/Connectivity 0003).
\$B grep -q " /sys/kernel/security " /proc/mounts || \$B mount -t securityfs securityfs /sys/kernel/security
lockdown=\$(\$B cat /sys/kernel/security/lockdown 2>&1)
echo "boot-test: kernel lockdown: \$lockdown"
[ "\$lockdown" = "none integrity [confidentiality]" ] || fail "the kernel is not locked down"
# An upgrade test from an image whose loader insists on 0 unlocks it through
# BOOT_TEST_SED; that is said, and nothing else may differ.
bpf=\$(C /bin/cat /proc/sys/kernel/unprivileged_bpf_disabled)
if C /bin/grep -qx "setting kernel.unprivileged_bpf_disabled 1" /sbin/init; then
  [ "\$bpf" = 1 ] || fail "unprivileged BPF is not locked off"
else
  echo "boot-test: unprivileged BPF left at \$bpf for this test (BOOT_TEST_SED)"
fi
# NetBpfLoad logs to the kernel log, netd to logcat (either may have rotated
# out by now: Android booting with the lock on is what proves they took it).
seen=""
\$B dmesg | \$B grep -q "NetBpfLoad: unprivileged BPF is locked off by the host" && seen="NetBpfLoad"
C /bin/docker exec smoke /system/bin/logcat -d -s NetdUpdatable 2>/dev/null | \$B grep -q "unprivileged BPF is locked off by the host" && seen="\$seen netd"
echo "boot-test: unprivileged BPF locked off, as logged by: \${seen:-neither}"
# netd hosts the DNS resolver, so it creates no BPF maps and loads no programs:
# neither CAP_BPF (39) nor CAP_SYS_ADMIN (21), either of which would allow it.
netd_caps=\$(C /bin/docker exec smoke /system/bin/sh -c 'grep CapEff /proc/\$(pidof -s netd)/status' 2>/dev/null | \$B awk '{print \$2}')
echo "boot-test: netd's effective capabilities: \${netd_caps:-none found}"
[ -n "\$netd_caps" ] || fail "netd is not running"
[ "\$(( 0x\$netd_caps & ((1 << 39) | (1 << 21)) ))" = 0 ] || fail "netd can create BPF maps"
# hardened_malloc (deploy/aosp/patches/bionic): every 64-bit process reserves
# its size-class regions up front, about 1.5 TiB of address space where Scudo
# reserves a few GiB, and none may have fallen back to Scudo.
if C /bin/docker exec smoke /system/bin/sh -c 'grep -q "instead of hardened_malloc" /system/lib64/libc.so' 2>/dev/null; then
  sizes=\$(C /bin/docker exec smoke /system/bin/sh -c 'for p in system_server surfaceflinger zygote64 netd com.android.systemui; do echo "\$p \$(grep VmSize /proc/\$(pidof -s \$p)/status | toybox tr -dc 0-9)"; done' 2>/dev/null)
  echo "\$sizes" | \$B sed 's/^/boot-test: hardened_malloc: VmSize kB of /'
  small=\$(echo "\$sizes" | \$B awk '\$2 < 1073741824 { print \$1 }' | \$B tr '\n' ' ')
  [ -z "\$small" ] || fail "processes without hardened_malloc's reservations: \$small"
  scudo=\$(C /bin/docker exec smoke /system/bin/logcat -d 2>/dev/null | \$B grep -c "instead of hardened_malloc")
  [ "\${scudo:-0}" = 0 ] || fail "\$scudo processes fell back to Scudo"
else
  echo "boot-test: hardened_malloc: not in this image"
fi
# An image that offers arm64 must be able to run it: ARM-only apps (SimpleX
# ships no x86_64 build) load through the native bridge, and ARM executables
# through the kernel's binfmt_misc handler, which Android's init registers.
abis=\$(C /bin/adb -s 127.0.0.1:15555 shell getprop ro.product.cpu.abilist | \$B tr -d '\r')
bridge=\$(C /bin/adb -s 127.0.0.1:15555 shell getprop ro.dalvik.vm.native.bridge | \$B tr -d '\r')
echo "boot-test: ABIs \$abis; native bridge \$bridge"
case "\$abis" in
*arm64-v8a*)
  C /bin/docker exec smoke /system/bin/sh -c "test -f /system/lib64/\$bridge" || fail "the image offers arm64 but its native bridge \$bridge is missing"
  # ARM executables (not apps' libraries) also need the kernel's binfmt_misc,
  # which the VM kernel leaves out.
  if C /bin/grep -q binfmt_misc /proc/filesystems; then
    arm=\$(C /bin/docker exec smoke /system/bin/sh -c "head -1 /proc/sys/fs/binfmt_misc/arm64_dyn" 2>/dev/null | \$B tr -d '\r')
    echo "boot-test: arm64 executables: \${arm:-not registered}"
    [ "\$arm" = enabled ] || fail "the arm64 binfmt_misc handler is not registered"
  else
    echo "boot-test: arm64 executables: no binfmt_misc in this kernel (apps' ARM libraries still load)"
  fi
  ;;
esac
# A runtime's region sets its timezone as virtnoded does (region.go):
# automatic detection off, then the zone through AlarmManager, which the
# system and running apps take at once.
C /bin/adb -s 127.0.0.1:15555 shell settings put global auto_time_zone 0
tzset=\$(C /bin/adb -s 127.0.0.1:15555 shell "cmd alarm set-timezone Asia/Tokyo; echo exit=\\\$?" | \$B tr -d '\r' | \$B tail -1)
tzdevice=\$(C /bin/adb -s 127.0.0.1:15555 shell "dumpsys time_zone_detector | grep -m1 'getDeviceTimeZone()'" | \$B tr -d '\r' | \$B sed 's/^ *//')
tzdate=\$(C /bin/adb -s 127.0.0.1:15555 shell date +%Z | \$B tr -d '\r')
echo "boot-test: timezone: set \$tzset; \$tzdevice; date \$tzdate"
echo "\$tzdevice" | \$B grep -q 'Asia/Tokyo' || fail "the system did not take the runtime's timezone"
[ "\$tzdate" = JST ] || fail "a new process does not see the runtime's timezone"
# Android's own networking (netd's firewall and routing, its DNS resolver)
# must work for apps: resolve a name from inside Android, through Tor (which
# may still be bootstrapping).
C /bin/bash -c 'grep -m1 "Bootstrapped 100%" /var/log/tor.log || tail -3 /var/log/tor.log'
resolved=""
for i in \$(\$B seq 1 90); do
  resolved=\$(C /bin/adb -s 127.0.0.1:15555 shell 'ping -c 1 -W 2 dns.google 2>&1 | head -1' | \$B tr -d '\r')
  echo "\$resolved" | \$B grep -q "^PING dns.google (" && break
  \$B sleep 2
done
echo "boot-test: network: \$resolved"
echo "\$resolved" | \$B grep -q "^PING dns.google (" || fail "Android cannot resolve names through Tor"
# Tor maps a .onion name to an address in its VirtualAddrNetwork (10.192.0.0/10)
# itself, so this checks the mapping without reaching the service.
onion=duckduckgogg42xjoc72x3sjasowoarfbgcmvfimaftt6twagswzczad.onion
mapped=\$(C /bin/adb -s 127.0.0.1:15555 shell "ping -c 1 -W 2 \$onion 2>&1 | head -1" | \$B tr -d '\r')
echo "boot-test: onion: \$mapped"
echo "\$mapped" | \$B grep -qE "^PING \$onion \\(10\\.(19[2-9]|2[0-5][0-9])\\." || fail "Android cannot resolve .onion names through Tor"
# As virtnoded's startViewerService does: Android's init starts the viewer
# service, so it runs with Android's environment (app_process needs
# ANDROID_ART_ROOT and friends, which docker exec does not pass).
echo "boot-test: starting the viewer as virtnoded does"
# The node leaves the runtime's viewer key for viewercrypt, which reads and
# removes it; this test's key is a dummy.
\$B timeout 60 C /bin/docker exec -e VIRTROID_VIEWER_AUTH_KEY=WlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlo= smoke /system/bin/sh -c '(umask 077; echo "\$VIRTROID_VIEWER_AUTH_KEY" > /data/local/tmp/virtroid-viewer-auth.key) && chown 1000:1000 /data/local/tmp/virtroid-viewer-auth.key'
\$B timeout 60 C /bin/docker exec smoke /system/bin/sh -c "setprop virtroid.viewer.client_ip 127.0.0.1; setprop virtroid.viewer.max_size 1280; setprop virtroid.viewer.bit_rate 4000000; setprop virtroid.viewer.audio_enabled false; setprop ctl.start virtroid_viewer"
listening=""
for i in \$(\$B seq 1 30); do
  listening=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "[ -S /data/local/tmp/virtroid-viewer/viewer.sock ] && [ -S /data/local/tmp/virtroid-viewer/scrcpy.sock ] && echo sockets" 2>/dev/null)
  [ -n "\$listening" ] && break
  \$B sleep 1
done
\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "getprop init.svc.virtroid_viewer; tail -5 /data/local/tmp/virtroid-viewer.log" 2>&1
memory "viewer started"
if [ -z "\$listening" ]; then
  # Where the streaming server is stuck: thread states, wait channels and
  # kernel stacks, read without anything that waits on the process's memory.
  echo "boot-test: --- viewer diagnostics ---"
  \$B timeout 60 C /bin/docker exec -d smoke /system/bin/sh -c 'CLASSPATH=/opt/virtroid/scrcpy-server.jar app_process / org.server.scrcpy.Server /127.0.0.1 1280 4000000 false false >/dev/null 2>&1 </dev/null'
  \$B sleep 20
  for c in /proc/[0-9]*/comm; do
    p=\${c%/comm}; p=\${p#/proc/}
    comm=\$(\$B cat \$c 2>/dev/null)
    state=\$(\$B grep -m1 '^State:' /proc/\$p/status 2>/dev/null | \$B cut -c8-)
    case "\$comm:\$state" in app_process*|main:*|dex2oat*|*:D*) ;; *) continue ;; esac
    echo "boot-test: pid \$p \$comm state=\$state \$(\$B grep -m1 '^Uid:' /proc/\$p/status)"
    for t in /proc/\$p/task/*; do
      echo "boot-test:   task \${t##*/} \$(\$B cat \$t/comm) \$(\$B grep -m1 '^State:' \$t/status | \$B cut -c8-) wchan=\$(\$B cat \$t/wchan)"
      \$B timeout 5 \$B cat \$t/stack 2>/dev/null | \$B head -6 | \$B sed 's/^/boot-test:     /'
    done | \$B head -80
  done
  fail "the viewer's sockets never opened"
fi
echo "boot-test: viewer listening on its private sockets"
# Apps share the runtime's network, so no viewer hop may be a TCP port, and the
# sockets' directory must be the viewer's (system) alone.
tcp=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "ss -ltn 2>/dev/null | grep -E ':(7007|7017) '" 2>/dev/null)
[ -z "\$tcp" ] || fail "the viewer still listens on a TCP port: \$tcp"
perms=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "stat -c '%a %U' /data/local/tmp/virtroid-viewer" 2>/dev/null | \$B tr -d '\r')
echo "boot-test: viewer socket directory: \$perms"
[ "\$perms" = "700 system" ] || fail "the viewer socket directory is open to others: \$perms"
# The streaming server reads the clipboard as the system user, under the android
# package's name, so what the owner copies reaches their phone (patches/frameworks/base 0003).
clip=\$(\$B timeout 30 C /bin/docker exec smoke /system/bin/sh -c "dumpsys package android | grep -E '(READ_CLIPBOARD_IN_BACKGROUND|SUPPRESS_CLIPBOARD_ACCESS_NOTIFICATION): granted=true' | sort -u | wc -l" 2>/dev/null | \$B tr -d ' \r')
[ "\$clip" = 2 ] || fail "the system user may not read the clipboard in the background (\${clip:-0} of 2 permissions granted)"
echo "boot-test: the system user may read the clipboard in the background"
leftover=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "ls /data/local/tmp/virtroid-viewer-auth.key 2>/dev/null")
[ -z "\$leftover" ] || fail "viewercrypt left the viewer key on disk"
# A viewer without the runtime's viewer key gets only viewercrypt's greeting
# (magic, length, its 91-byte key, a 32-byte nonce: 133 bytes), never its
# proof, and must not reach the streaming server, which accepts one client.
unproven=\$(\$B timeout 30 C /bin/docker exec smoke /system/bin/sh -c "{ printf 'VRTENC2\\n\\000\\133'; echo MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEYlO/iFyod1pk3kttzLxSC0rsI1hKh2mrC2lnpQ69pt+pY5Yrf3XjsHU2flyVEAIdeJwPTdrGTSBksXJRZg9JXg== | toybox base64 -d; toybox head -c 32 /dev/zero; sleep 3; } | toybox timeout 8 toybox nc -U /data/local/tmp/virtroid-viewer/viewer.sock | toybox wc -c" 2>/dev/null | \$B tr -dc '0-9')
echo "boot-test: a viewer without the key received \${unproven:-0} bytes"
[ "\${unproven:-0}" = 133 ] || fail "viewercrypt answered a viewer without the key with \${unproven:-0} bytes, not just its 133-byte greeting"
still=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "[ -S /data/local/tmp/virtroid-viewer/scrcpy.sock ] && echo open")
[ "\$still" = open ] || fail "a viewer without the key reached the streaming server"
# Pull video as a viewer would, straight from the streaming server (the
# encryption proxy dials it the same way for each client), for 12 seconds:
# a working stream does not end on its own. The screen size alone is 8
# bytes; a working encoder sends at least a key frame.
\$B timeout 40 C /bin/docker exec smoke /system/bin/sh -c "(sleep 20) | timeout 12 toybox nc -U /data/local/tmp/virtroid-viewer/scrcpy.sock | wc -c" >/run/streamed 2>/dev/null &
stream_pid=\$!
# While it streams, the capture display must be secure: windows apps mark
# as secure are drawn only on secure displays, and are black otherwise.
\$B sleep 6
secure=\$(\$B timeout 15 C /bin/docker exec smoke /system/bin/sh -c "dumpsys display | grep -m1 -E 'scrcpy.*FLAG_SECURE'" 2>/dev/null)
wait \$stream_pid
streamed=\$(\$B tr -dc '0-9' </run/streamed)
echo "boot-test: streamed \${streamed:-0} bytes in 12s"
echo "boot-test: capture display: \$(echo "\${secure:-not secure}" | \$B cut -c1-160)"
if [ "\${streamed:-0}" -lt 10000 ]; then
  \$B timeout 30 C /bin/docker exec smoke /system/bin/sh -c "tail -20 /data/local/tmp/virtroid-viewer.log; logcat -d -b main,system,crash 2>/dev/null | grep -iE 'scrcpy|codec|C2|MediaCodec|dma_heap|AndroidRuntime|FATAL' | tail -40" 2>&1 | \$B sed 's/^/boot-test:   /'
  fail "the viewer did not stream video"
fi
if [ -z "\$secure" ]; then
  \$B timeout 30 C /bin/docker exec smoke /system/bin/sh -c "tail -20 /data/local/tmp/virtroid-viewer.log" 2>&1 | \$B sed 's/^/boot-test:   /'
  fail "the viewer's capture display is not secure, so protected windows would be black"
fi
# A congested viewer: while the screen keeps changing (an idle screen sends
# only about 14 KB/s), read the stream at about 512 kbps for 40 seconds. The
# encoder must lower its bitrate rather than let video queue on the way.
echo "boot-test: reading the stream slowly, as a congested viewer would"
\$B timeout 60 C /bin/docker exec -e VIRTROID_VIEWER_AUTH_KEY=WlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlo= smoke /system/bin/sh -c '(umask 077; echo "\$VIRTROID_VIEWER_AUTH_KEY" > /data/local/tmp/virtroid-viewer-auth.key) && chown 1000:1000 /data/local/tmp/virtroid-viewer-auth.key'
\$B timeout 60 C /bin/docker exec smoke /system/bin/sh -c "setprop ctl.stop virtroid_viewer; sleep 3; setprop ctl.start virtroid_viewer"
for i in \$(\$B seq 1 30); do
  \$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "[ -S /data/local/tmp/virtroid-viewer/scrcpy.sock ]" 2>/dev/null && break
  \$B sleep 1
done
\$B timeout 60 C /bin/docker exec -d smoke /system/bin/sh -c "i=0; while [ \\\$i -lt 60 ]; do am start -W -a android.settings.SETTINGS >/dev/null 2>&1; sleep 0.7; input keyevent 3; sleep 0.7; i=\\\$((i+1)); done"
\$B timeout 90 C /bin/docker exec smoke /system/bin/sh -c "(sleep 50) | toybox timeout 40 toybox nc -U /data/local/tmp/virtroid-viewer/scrcpy.sock | (i=0; n=0; while [ \\\$i -lt 160 ]; do c=\\\$(toybox dd bs=16384 count=1 2>/dev/null | toybox wc -c); n=\\\$((n+c)); sleep 0.25; i=\\\$((i+1)); done; echo \\\$n > /data/local/tmp/slow-read.count)" >/dev/null 2>&1
slow=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "cat /data/local/tmp/slow-read.count 2>/dev/null" | \$B tr -dc '0-9')
adapted=\$(\$B timeout 20 C /bin/docker exec smoke /system/bin/sh -c "grep -E 'Video bitrate|Cannot change the video bitrate' /data/local/tmp/virtroid-viewer.log | tail -4" 2>/dev/null | \$B tr -d '\r')
echo "boot-test: the slow viewer read \${slow:-0} bytes; bitrate:"
echo "\${adapted:-  unchanged}" | \$B sed 's/^/boot-test:   /'
if ! echo "\$adapted" | \$B grep -q "Video bitrate"; then
  \$B timeout 30 C /bin/docker exec smoke /system/bin/sh -c "tail -25 /data/local/tmp/virtroid-viewer.log" 2>&1 | \$B sed 's/^/boot-test:   /'
  fail "the encoder did not lower its bitrate for a slow viewer"
fi
echo "boot-test: cpu.max \$(C /bin/bash -c 'cat /sys/fs/cgroup/docker/*/cpu.max' 2>&1 | \$B head -1)"
echo "boot-test: lmkd \$(C /bin/adb -s 127.0.0.1:15555 shell getprop init.svc.lmkd | \$B tr -d '\r'), docker exec: \$(C /bin/docker exec smoke /system/bin/getprop sys.boot_completed)"
# BOOT_TEST_APKS: each app installs, starts, and is still running 20 seconds
# later without native-library errors.
# Starts a package's launcher activity (Android 16's monkey no longer does).
launch() { # launch PACKAGE PORT
  comp=\$(C /bin/adb -s 127.0.0.1:\$2 shell "cmd package resolve-activity --brief -c android.intent.category.LAUNCHER \$1 | toybox tail -1" | \$B tr -d '\r')
  C /bin/adb -s 127.0.0.1:\$2 shell am start -n "\$comp" >/dev/null 2>&1
}
if C /bin/test -d /tmp/apks; then
  for apk in \$(C /bin/bash -c 'ls /tmp/apks/*.apk'); do
    C /bin/adb -s 127.0.0.1:15555 install -r -g "\$apk" 2>&1 | \$B tail -1 | \$B grep -q Success || fail "could not install \$apk"
  done
  for pkg in \$(C /bin/adb -s 127.0.0.1:15555 shell pm list packages -3 | \$B tr -d '\r' | \$B sed 's/^package://'); do
    C /bin/adb -s 127.0.0.1:15555 shell logcat -c
    launch "\$pkg" 15555
    \$B sleep 20
    pid=\$(C /bin/adb -s 127.0.0.1:15555 shell pidof "\$pkg" | \$B tr -d '\r')
    abi=\$(C /bin/adb -s 127.0.0.1:15555 shell dumpsys package "\$pkg" | \$B grep -m1 -o 'primaryCpuAbi=[^ ]*' | \$B tr -d '\r')
    errors=\$(C /bin/adb -s 127.0.0.1:15555 shell "logcat -d -b main,crash | grep -E 'FATAL EXCEPTION|UnsatisfiedLinkError|NativeBridge.*(fail|error)|ndk_translation.*(fail|error)' | head -5" | \$B tr -d '\r')
    echo "boot-test: app \$pkg \$abi pid \${pid:-none}"
    [ -z "\$errors" ] || { echo "\$errors" | \$B sed 's/^/boot-test:   /'; fail "\$pkg hit native-library errors"; }
    if [ -z "\$pid" ]; then
      C /bin/adb -s 127.0.0.1:15555 shell "logcat -d -b main,crash | grep -E 'Abort message|Fatal signal|CHECK failed|berberis|ActivityManager.*(died|Kill)' | tail -12" | \$B tr -d '\r' | \$B sed 's/^/boot-test:   /'
      fail "\$pkg did not keep running"
    fi
  done
fi

# overlays_alone WHEN: no overlay was mounted on an upper directory another
# still used, the hazard of the id-mapped rootfs (the wrapper replaces
# Docker's overlay with its own on the same upper and work directories). The
# kernel warns of each; its log holds 128 KiB, so this runs twice, before
# early lines could be lost.
overlays_alone() {
  n=\$(\$B dmesg | \$B grep -c "is in-use as upperdir/workdir")
  echo "boot-test: overlays sharing an upper directory (\$1): \$n"
  if [ "\$n" != 0 ]; then
    \$B dmesg | \$B grep -B4 "is in-use as upperdir/workdir" | \$B head -24 | \$B sed 's/^/boot-test:   /'
    fail "two overlays used one upper directory"
  fi
}
# The same system_server as at boot, at least 75 s on (a restarted
# system_server finishes booting again, so boot_completed doesn't show it),
# and no crash of the system process logged.
left=\$((booted_at + 75 - \$(\$B date +%s)))
[ "\$left" -le 0 ] || \$B sleep "\$left"
now=\$(C /bin/docker exec smoke /system/bin/pidof system_server 2>/dev/null | \$B tr -d '\r')
crashes=\$(C /bin/docker exec smoke /system/bin/logcat -d -b crash 2>/dev/null | \$B grep -c "FATAL EXCEPTION IN SYSTEM PROCESS")
echo "boot-test: system_server pid \$system_server at boot, \${now:-none} \$((\$(\$B date +%s) - booted_at)) s on; \$crashes system-process crashes"
if [ -z "\$system_server" ] || [ "\$now" != "\$system_server" ] || [ "\$crashes" != 0 ]; then
  C /bin/docker exec smoke /system/bin/logcat -d -b crash 2>/dev/null | \$B grep -E -A3 "FATAL EXCEPTION IN SYSTEM PROCESS" | \$B head -24 | \$B sed 's/^/boot-test:   /'
  fail "system_server did not stay up"
fi
overlays_alone "after the first runtime's checks"

booted_on() { # booted_on PORT TRIES: Android finished booting
  for i in \$(\$B seq 1 \$2); do
    C /bin/adb connect 127.0.0.1:\$1 >/dev/null 2>&1
    [ "\$(C /bin/adb -s 127.0.0.1:\$1 shell getprop sys.boot_completed 2>/dev/null | \$B tr -d '\r')" = 1 ] && return 0
    \$B sleep 4
  done
  return 1
}
# Each start presents another phone (virtnoded's persona.go) on the runtime's
# same data. What Android took from the build when it made that data must
# follow the phone it is now: the device name, which any app reads and the
# file picker shows as the storage's name, and the build the settings were
# made on. A name the owner gave the device stays theirs.
G() { C /bin/adb -s 127.0.0.1:15555 shell "\$1" | \$B tr -d '\r'; }
first_model=\$(G 'getprop ro.product.model')
first_build=\$(G 'getprop ro.build.id')
again_as() { # again_as MODEL BUILD_ID: the runtime stopped as virtnoded stops it, then started as that phone
  C /bin/docker stop -t 20 smoke >/dev/null
  C /bin/docker rm smoke >/dev/null
  C /bin/adb disconnect 127.0.0.1:15555 >/dev/null 2>&1
  # Quoted as virtnoded quotes a value with spaces for ReDroid's init.
  smoke "'ro.product.model=\"\$1\"'" "ro.build.id=\$2" >/dev/null || fail "docker run as a \$1"
  booted_on 15555 90 || fail "Android did not boot again as a \$1"
  name=\$(G 'settings get global device_name')
  made=\$(G 'settings get global database_creation_buildid')
  echo "boot-test: started again as a \$(G 'getprop ro.product.model') \$(G 'getprop ro.build.id'): device name \$name, settings made on \$made"
}
again_as "Pixel 8 Pro" CP1A.260505.005
[ "\$name" = "Pixel 8 Pro" ] || fail "the device name is still \$name, not this start's phone's"
[ "\$made" = CP1A.260505.005 ] || fail "the settings still say they were made on \$made"
stale=\$(G 'settings list global; settings list secure; settings list system' | \$B grep -F -e "\$first_model" -e "\$first_build")
[ -z "\$stale" ] || { echo "\$stale" | \$B sed 's/^/boot-test:   /'; fail "settings still name the first start's \$first_model \$first_build"; }
G 'settings put global device_name "Boot test phone"'
again_as SM-S901B BP2A.250605.031.A3
[ "\$name" = "Boot test phone" ] || fail "the owner's name for the device became \$name"
[ "\$made" = BP2A.250605.031.A3 ] || fail "the settings still say they were made on \$made"

# BOOT_TEST_UPGRADE_FROM (the third disk): Android from the older image
# writes its data, then this image boots on the same data.
android() { # android NAME IMAGE PORT [ARGS]: ARGS, one string, to Android's init
  prepare "\$2" "\$1" || fail "prepare \$1 of \$2"
  eval "C /bin/docker run -d --name \$1 \$(confine "\$2" "\$1")" -p 127.0.0.1:\$3:5555 \
    --memory \${NODE_RUNTIME_MEMORY_BYTES:-3221225472} --memory-swap \${NODE_RUNTIME_MEMORY_BYTES:-3221225472} \
    --cpus 2 --shm-size \${NODE_RUNTIME_SHM_BYTES:-268435456} \
    -v /srv/virtroid/runtimes/upgrade/data:/data "\$2" androidboot.use_memfd=1 androidboot.redroid_gpu_mode=guest \
    androidboot.redroid_width=720 androidboot.redroid_height=1280 androidboot.redroid_dpi=320 \${4:-} >/dev/null || fail "docker run \$2"
}
if [ -n "$older_disk" ] && [ -b "$older_disk" ]; then
  C /bin/docker rm -f smoke >/dev/null
  old=\$(C /bin/docker load -i $older_disk | \$B sed -n 's/^Loaded image: //p' | \$B head -1)
  [ -n "\$old" ] || fail "could not load the older image"
  C /bin/mkdir -p /srv/virtroid/runtimes/upgrade/data
  # A user build as the older image (our own, before release keys) accepts
  # only authorized adb keys too.
  authorize_adb /srv/virtroid/runtimes/upgrade/data
  android upgrade-old "\$old" 15556
  booted_on 15556 90 || fail "the older image \$old did not boot"
  echo "boot-test: upgrade: \$old booted, Android \$(C /bin/adb -s 127.0.0.1:15556 shell getprop ro.build.version.release | \$B tr -d '\r')"
  if C /bin/test -d /tmp/apks; then
    for apk in \$(C /bin/bash -c 'ls /tmp/apks/*.apk'); do
      C /bin/adb -s 127.0.0.1:15556 install -r -g "\$apk" 2>&1 | \$B tail -1 | \$B grep -q Success || fail "could not install \$apk on \$old"
    done
    for pkg in \$(C /bin/adb -s 127.0.0.1:15556 shell pm list packages -3 | \$B tr -d '\r' | \$B sed 's/^package://'); do
      launch "\$pkg" 15556
    done
    \$B sleep 20
  fi
  before=\$(C /bin/adb -s 127.0.0.1:15556 shell pm list packages -3 | \$B tr -d '\r' | \$B sort | \$B tr '\n' ' ')
  C /bin/docker stop -t 60 upgrade-old >/dev/null
  C /bin/docker rm upgrade-old >/dev/null
  C /bin/adb disconnect 127.0.0.1:15556 >/dev/null 2>&1
  authorize_adb /srv/virtroid/runtimes/upgrade/data
  # As virtnoded starts a saved runtime: as a phone, here not the older one.
  android upgrade-new "\$NODE_RUNTIME_IMAGE" 15557 "ro.product.model=SM-S928B ro.build.id=BP4A.251205.006"
  booted_on 15557 150 || {
    C /bin/docker logs --tail 40 upgrade-new 2>&1 | \$B sed 's/^/boot-test:   /'
    fail "this image did not boot on the older image's data"
  }
  name=\$(C /bin/adb -s 127.0.0.1:15557 shell settings get global device_name | \$B tr -d '\r')
  echo "boot-test: upgrade: device name \$name"
  [ "\$name" = SM-S928B ] || fail "on the older image's data the device name is still \$name"
  after=\$(C /bin/adb -s 127.0.0.1:15557 shell pm list packages -3 | \$B tr -d '\r' | \$B sort | \$B tr '\n' ' ')
  echo "boot-test: upgrade: booted \$(C /bin/adb -s 127.0.0.1:15557 shell getprop ro.build.version.release | \$B tr -d '\r') on that data; apps before: \${before:-none}; after: \${after:-none}"
  [ "\$before" = "\$after" ] || fail "apps changed across the upgrade"
  for pkg in \$after; do
    pkg=\${pkg#package:}
    C /bin/adb -s 127.0.0.1:15557 shell logcat -c
    launch "\$pkg" 15557
    \$B sleep 20
    pid=\$(C /bin/adb -s 127.0.0.1:15557 shell pidof "\$pkg" | \$B tr -d '\r')
    echo "boot-test: upgrade: \$pkg pid \${pid:-none}"
    [ -n "\$pid" ] || fail "\$pkg did not run after the upgrade"
  done
fi
# BOOT_TEST_GNSS_PROBE: the node itself starts a runtime from the stand-in
# control plane, opens its sealed region and serves its place; an app in it
# must see ordinary GPS fixes there (deploy/aosp/gnss-feed.md).
if C /bin/test -f /tmp/gnss-probe.apk; then
  echo "boot-test: --- location: the node runs a runtime with a sealed region ---"
  # One Android at a time fits the VM.
  C /bin/docker rm -f smoke upgrade-new >/dev/null 2>&1
  SP=http://10.0.2.2:18580
  ct=$location_container
  post() { \$B wget -q -O /dev/null --header 'Content-Type: application/json' --post-data "\$2" "\$SP\$1" || fail "the stand-in control plane refused \$1"; }
  state() { \$B wget -q -O - "\$SP/test/runtime" 2>/dev/null; }
  X() { \$B timeout 60 C /bin/docker exec "\$ct" /system/bin/sh -c "\$1" 2>/dev/null | \$B tr -d '\r'; }
  post /test/region '{"latitude":35.6762,"longitude":139.6503,"timezone":"Asia/Tokyo"}'
  post /test/run '{}'
  for i in \$(\$B seq 1 150); do
    state | \$B grep -q '^connection online' && break
    \$B sleep 4
  done
  state | \$B tail -8 | \$B cut -c1-200 | \$B sed 's/^/boot-test:   /'
  state | \$B grep -q '^connection online' || { C /bin/tail -20 /run/virtnoded.log; fail "the node did not bring its runtime online"; }
  model=\$(X 'getprop ro.product.model')
  echo "boot-test: location: the node's runtime is a \$model named \$(X 'settings get global device_name'), timezone \$(X 'getprop persist.sys.timezone')"
  [ "\$(X 'settings get global device_name')" = "\$model" ] || fail "the node's runtime is not named as its phone"
  # Through docker exec, not docker cp: Docker cannot write into the rootfs of
  # a runtime in a user namespace, and refuses even a copy below /data.
  C /bin/sh -c "docker exec -i \$ct /system/bin/sh -c 'cat > /data/local/tmp/gnss-probe.apk' < /tmp/gnss-probe.apk" || fail "could not copy the probe into the runtime"
  X 'pm install -r -g /data/local/tmp/gnss-probe.apk' | \$B grep -q Success || fail "could not install the probe"
  X 'logcat -c'
  X 'am start -W -n io.virtroid.gnssprobe/.Probe' >/dev/null
  # near LAT LON: the probe's last fix is from GPS, not mock, within about
  # 50 m of the place, with at least 8 satellites used in it.
  near() {
    X 'logcat -d -s GnssProbe' | \$B grep ' fix ' | \$B tail -1 | \$B awk -v lat=\$1 -v lon=\$2 '{
      for (i = 1; i <= NF; i++) { n = index(\$i, "="); if (n) v[substr(\$i, 1, n - 1)] = substr(\$i, n + 1) }
    } END {
      dlat = v["lat"] - lat; dlon = v["lon"] - lon
      if (dlat < 0) dlat = -dlat; if (dlon < 0) dlon = -dlon
      exit !(v["provider"] == "gps" && v["mock"] == "false" && v["satellites"] + 0 >= 8 && dlat < 0.0005 && dlon < 0.0005)
    }'
  }
  for i in \$(\$B seq 1 30); do near 35.6762 139.6503 && break; \$B sleep 2; done
  probed=\$(X 'logcat -d -s GnssProbe')
  echo "\$probed" | \$B grep -E ' (receiver|fix|sky|nmea) ' | \$B tail -4 | \$B cut -c1-260 | \$B sed 's/^/boot-test:   /'
  near 35.6762 139.6503 || fail "no GPS fix at the place, with the satellites used in it"
  receiver=\$(echo "\$probed" | \$B sed -n 's/.* receiver name=\(.*\) year=\([0-9]*\) .*/\1, \2/p' | \$B tail -1)
  echo "boot-test: location: apps see GNSS hardware \${receiver:-none}"
  case "\$receiver" in ''|null*|*Cuttlefish*|*', 0') fail "apps see no real GNSS hardware";; esac
  sky=\$(echo "\$probed" | \$B grep ' sky ' | \$B tail -1)
  echo "\$sky" | \$B awk '{ for (i = 1; i <= NF; i++) { n = index(\$i, "="); if (n) v[substr(\$i, 1, n - 1)] = substr(\$i, n + 1) } } END { exit !(v["signals"] + 0 >= 20 && v["used"] + 0 >= 8) }' ||
    fail "the sky apps see is too thin: \$sky"
  nmea=\$(echo "\$probed" | \$B grep ' nmea ' | \$B tail -1)
  for sentence in GGA GSA GSV RMC; do
    echo "\$nmea" | \$B grep -q "\$sentence=" || fail "no \$sentence in the NMEA apps see: \$nmea"
  done
  # The owner picks another place: the node takes it at its next reconcile.
  post /test/region '{"latitude":51.5074,"longitude":-0.1278,"timezone":"Europe/London"}'
  for i in \$(\$B seq 1 45); do near 51.5074 -0.1278 && break; \$B sleep 2; done
  near 51.5074 -0.1278 || fail "no GPS fix at the new place"
  echo "boot-test: location: moved to the new place, timezone \$(X 'getprop persist.sys.timezone')"
  [ "\$(X 'getprop persist.sys.timezone')" = Europe/London ] || fail "the timezone did not follow the region"
  # And a region taken away leaves no fix.
  post /test/region/remove '{}'
  fixes=1
  for i in \$(\$B seq 1 10); do
    X 'logcat -c'
    \$B sleep 6
    fixes=\$(X 'logcat -d -s GnssProbe' | \$B grep -c ' fix ')
    [ "\$fixes" = 0 ] && break
  done
  echo "boot-test: location: without a region, \$fixes fixes in 6 s"
  [ "\$fixes" = 0 ] || fail "fixes go on without a region"
  # A viewer server that dies while idle, before any phone connects, leaves
  # the service running and both socket files behind. The node must see that
  # at the next prepare and start a fresh server, not hand the phone a dead
  # stream. The prepares are the control plane's, signed, sent to the node's
  # own port from inside the VM (its firewall closes it to the outside).
  echo "boot-test: --- viewer: the node replaces an idle server that died ---"
  V=/data/local/tmp/virtroid-viewer
  vprepare() {
    vbody='{"runtime_id":"$location_runtime","max_size":1280,"bit_rate":8000000}'
    \$B wget -q -O /run/viewer-sign --post-data "\$vbody" "\$SP/test/viewer/sign" || fail "the stand-in would not sign a viewer prepare"
    set --
    while IFS= read -r h; do set -- "\$@" --header "\$h"; done </run/viewer-sign
    \$B wget -q -T 120 -O /run/viewer-prepared --header 'Content-Type: application/json' "\$@" --post-data "\$vbody" \
      http://127.0.0.1:8090/api/v1/internal/viewer/prepare || { C /bin/tail -20 /run/virtnoded.log; return 1; }
  }
  # spid: the scrcpy server's pid, found by its command line, not taken from
  # the node's own record of it. The name is split so this shell's own
  # command line doesn't match.
  spid() { X 'c=org.server.scrcpy; for p in /proc/[0-9]*; do grep -qaF "\$c.Server" \$p/cmdline 2>/dev/null && echo \${p#/proc/}; done' | \$B tr '\n' ' ' | \$B sed 's/ \$//'; }
  vprepare || fail "the node's viewer prepare failed"
  first=\$(spid)
  vprepare || fail "a second viewer prepare failed"
  again=\$(spid)
  echo "boot-test: viewer: server pid \${first:-none} (node's record: \$(X "cat \$V/server.pid 2>/dev/null")), then \${again:-none} after a second prepare"
  [ -n "\$first" ] && [ "\$again" = "\$first" ] || fail "the node did not reuse its live idle viewer server"
  X "kill -ABRT \$first"
  # Gone, or a zombie its shell has not reaped (not while crash_dump holds it).
  for i in \$(\$B seq 1 30); do
    X "grep '^State:' /proc/\$first/status 2>/dev/null" | \$B grep -qvE 'State:[[:space:]]+[ZX]' || break
    \$B sleep 1
  done
  left=\$(X "getprop init.svc.virtroid_viewer; [ -S \$V/viewer.sock ] && [ -S \$V/scrcpy.sock ] && echo sockets")
  echo "boot-test: viewer: server \$first killed while idle; left behind: \$(echo \$left)"
  [ "\$(echo \$left)" = "running sockets" ] || fail "a dead idle server no longer leaves its sockets behind, so this check proves nothing"
  vprepare || fail "the viewer prepare after the server died failed"
  fresh=\$(spid)
  echo "boot-test: viewer: after the next prepare, server pid \${fresh:-none}"
  [ -n "\$fresh" ] && [ "\$fresh" != "\$first" ] || fail "the node reused the dead viewer server"
  state | \$B grep 'idle viewer server' | \$B tail -1 | \$B sed 's/^/boot-test:   /'
  state | \$B grep -q 'idle viewer server was not usable (server-exited)' || fail "the node did not log why it replaced the viewer"
  # The next viewer's connection, as viewercrypt makes it for each client.
  streamed=\$(X "(sleep 20) | timeout 12 toybox nc -U \$V/scrcpy.sock | wc -c" | \$B tr -dc '0-9')
  echo "boot-test: viewer: the fresh server streamed \${streamed:-0} bytes in 12s"
  [ "\${streamed:-0}" -ge 10000 ] || fail "the viewer after the dead one did not stream video"
  # The runtime's data outlives a stop and a crash. Apps keep links in their
  # data, as F-Droid does, which a stop must save and a start bring back as
  # links; a named pipe holds nothing and is left out. A container that dies
  # mid-session comes back with what it had, not with the last save.
  echo "boot-test: --- persistence: links through a stop and a start, then a crash ---"
  L=/data/local/tmp/boot-test-links
  X "mkdir -p \$L && echo page > \$L/index.html && ln -s /data/user/0/org.fdroid.fdroid/files/index.html \$L/absolute && ln -s index.html \$L/relative && ln -s /nowhere \$L/dangling && mkfifo \$L/pipe"
  [ "\$(X "readlink \$L/absolute")" = /data/user/0/org.fdroid.fdroid/files/index.html ] || fail "could not make the test's links"
  post /test/stop '{}'
  for i in \$(\$B seq 1 60); do
    state | \$B grep -q '^status stopped' && state | \$B grep -q 'Blob manifest prepared' && break
    \$B sleep 4
  done
  state | \$B grep -E '^status|Reconcile failed|Blob manifest' | \$B tail -3 | \$B cut -c1-220 | \$B sed 's/^/boot-test:   /'
  state | \$B grep -q 'Blob manifest prepared' || fail "the stop did not save the runtime's data"
  post /test/run '{}'
  for i in \$(\$B seq 1 150); do
    state | \$B grep -q '^connection online' && break
    \$B sleep 4
  done
  state | \$B grep -q '^connection online' || { C /bin/tail -20 /run/virtnoded.log; fail "the runtime did not come back after its stop"; }
  state | \$B grep -q 'restored from encrypted userdata blob' || fail "the start did not restore the saved data"
  [ "\$(X "readlink \$L/absolute")" = /data/user/0/org.fdroid.fdroid/files/index.html ] || fail "the absolute link did not come back"
  [ "\$(X "readlink \$L/relative")" = index.html ] || fail "the relative link did not come back"
  [ "\$(X "readlink \$L/dangling")" = /nowhere ] || fail "the dangling link did not come back"
  [ "\$(X "cat \$L/relative")" = page ] || fail "the relative link does not lead to its file"
  [ "\$(X "[ -e \$L/pipe ] && echo kept || echo left-out")" = left-out ] || fail "the named pipe came back"
  echo "boot-test: persistence: links came back through a stop and a start, the pipe did not"
  X "echo unsaved > \$L/after-the-save"
  C /bin/docker kill "\$ct" >/dev/null || fail "could not kill the runtime's container"
  for i in \$(\$B seq 1 60); do
    state | \$B grep -q "unsaved copy of the last session" && break
    \$B sleep 4
  done
  state | \$B grep -q "unsaved copy of the last session" || { C /bin/tail -20 /run/virtnoded.log; fail "the node did not start from the unsaved data after a crash"; }
  # The node reports the start right after that line; wait past it.
  \$B sleep 8
  for i in \$(\$B seq 1 150); do
    state | \$B grep -q '^connection online' && break
    \$B sleep 4
  done
  state | \$B grep -q '^connection online' || fail "the runtime did not come back after its container died"
  [ "\$(X "cat \$L/after-the-save")" = unsaved ] || fail "a crash lost what the session wrote after its last save"
  echo "boot-test: persistence: a container that died came back with its unsaved data"
fi
overlays_alone "at the end"
echo "boot-test: --- virtnoded log ---"
C /bin/cat /run/virtnoded.log | \$B tail -8
echo "boot-test: PASS"
if [ -n "${BOOT_TEST_KEEP:-}" ]; then
  echo "boot-test: kept up, debug shell on ttyS1"
  while true; do \$B sh </dev/ttyS1 >/dev/ttyS1 2>&1; done
fi
\$B poweroff -f
EOF
chmod 755 initrd/init
# C runs a command in the VM's root, for the debug shell.
printf '#!/bin/busybox sh\nexec /bin/busybox env -i HOME=/run/root PATH=/bin TMPDIR=/run/tmp /bin/busybox chroot /proc/$(/bin/busybox cat /guest.pid)/root "$@"\n' > initrd/bin/C
chmod 755 initrd/bin/C
(cd initrd && find . | cpio -o -H newc --quiet | gzip -1) > initrd.gz
# Sparse. Room for two runtime images and their data: the upgrade check loads
# the older image beside this one, and our own Android build alone fills
# about 4 GiB once Docker has stored and unpacked it. A runtime image under
# test (BOOT_TEST_RUNTIME_IMAGE) is a third.
truncate -s "$([ -n "$runtime_disk" ] && echo 24G || echo 16G)" data.img
# The location check's runtime keeps the node's minimum free space as well.
[ -z "$standin" ] || truncate -s 32G data.img

qemu=$(nix --extra-experimental-features 'nix-command flakes' build --no-link --print-out-paths \
  --inputs-from "$flake" nixpkgs#qemu_kvm)
timeout "${BOOT_TEST_TIMEOUT:-$([ -n "$standin" ] && echo 2100 || echo 1200)}" "$qemu/bin/qemu-system-x86_64" -enable-kvm -cpu host -smp "${BOOT_TEST_VCPUS:-2}" -m 4096 \
  -nographic -no-reboot -serial mon:stdio -serial "unix:$work/debug.sock,server=on,wait=off" \
  -kernel "$img/runtime/bzImage" -initrd initrd.gz -append "console=ttyS0 panic=-1 loglevel=4" \
  -drive "file=$img/root/root.img,format=raw,if=virtio,readonly=on" \
  -drive file=data.img,format=raw,if=virtio "${extra_disks[@]}" \
  -netdev user,id=n0,ipv6-net=2001:db8:1::/64 -device virtio-net-pci,netdev=n0 | tee "$work/console.log"
[ -z "$standin" ] || sed 's/^/boot-test: stand-in: /' "$work/standin.log" | tail -15
grep -aq "boot-test: PASS" "$work/console.log"
