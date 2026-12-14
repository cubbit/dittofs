//go:build linux && nfsv4live

package fixture

import (
	"os/exec"
	"strings"
	"testing"
)

// TestReexportV41 reproduces the knfsd-v41 re-export shape the ditto perf
// night uses (bench/ditto/competitors.sh, start_reexport) and mounts it over
// NFSv4.1 on the same host. It is a diagnostic for #8159, run only with the
// nfsv4live build tag on a host whose nfsd is idle.
func TestReexportV41(t *testing.T) {
	script := `
set -eu
if [ "$(cat /proc/fs/nfsd/threads 2>/dev/null || echo 0)" != 0 ]; then
  echo "another knfsd is running (threads != 0); refusing" >&2
  exit 2
fi
dir=/var/tmp/fsfuzz-8159
mount=$dir/mnt
cleanup() {
  umount -l "$mount" 2>/dev/null || true
  rpc.nfsd 0 2>/dev/null || true
  exportfs -u "127.0.0.1:$dir/exp" 2>/dev/null || true
}
trap cleanup EXIT
rm -rf "$dir"
mkdir -p "$dir/exp/ref" "$mount"
chmod 711 "$dir/exp"
chmod 777 "$dir/exp/ref"
exportfs -i -o "rw,no_root_squash,no_subtree_check,secure,fsid=0" "127.0.0.1:$dir/exp"
rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 --nfs-version 3 --nfs-version 4.1 --no-udp --grace-time 10 8
for i in $(seq 30); do
  [ "$(cat /proc/fs/nfsd/v4_end_grace 2>/dev/null || echo N)" = Y ] && break
  sleep 1
done
[ "$(cat /proc/fs/nfsd/v4_end_grace)" = Y ] || { echo "grace never ended" >&2; exit 3; }
mount -t nfs -o vers=4.1,proto=tcp,sec=sys,clientaddr=127.0.0.1 127.0.0.1:/ "$mount"
test -d "$mount/ref"
echo REACHED
`
	out, err := exec.Command("sudo", "-n", "bash", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("reexport v4.1 mount: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "REACHED") {
		t.Fatalf("mount did not reach the export:\n%s", out)
	}
}
