//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/aws/eks-anywhere/pkg/executables"
	"github.com/aws/eks-anywhere/test/framework"
)

type stalledVM struct {
	machineUID types.UID
	providerID string
}

// This rehearsal creates its own throwaway cluster. The upgrade CLI retains its
// stock bundle. Only a replacement that actually failed stock bootstrap gets a
// local repair; the released upgrade must then finish and replace the old nodes.
func runKMSRecoveryUpgrade(t *testing.T, f *framework.ClusterE2ETest, client kubernetes.Interface, stock, candidate string, opts []framework.CommandOpt) map[string]stalledVM {
	t.Helper()
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]+$`).MatchString(stock) || !regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]+@sha256:[a-f0-9]{64}$`).MatchString(candidate) {
		t.Fatal("unexpected stock or digest-pinned guest image reference")
	}
	binary, err := framework.DefaultLocalEKSABinaryPath()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"upgrade", "cluster", "-f", f.ClusterConfigLocation, "-v", "6"}
	for _, opt := range opts {
		if err := opt(&binary, &args); err != nil {
			t.Fatal(err)
		}
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--bundles-override") {
			t.Fatal("stock upgrade must not use a bundle override")
		}
	}
	binDir, err := framework.DefaultLocalEKSABinDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", f.KubeconfigFilePath())
	if err != nil {
		t.Fatal(err)
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	stopAt, stop := context.WithTimeout(context.Background(), 65*time.Minute)
	defer stop()
	cmd := exec.CommandContext(stopAt, binary, args...)
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	log, err := os.OpenFile(filepath.Join(t.TempDir(), "upgrade.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		finished <- cmd.Wait()
		close(finished)
	}()
	defer func() { stop(); <-finished }()

	recovered := make(map[string]stalledVM)
	seen := make(map[string]bool)
	for len(recovered) < 2 {
		select {
		case err := <-finished:
			t.Fatalf("stock CLI exited before both stalled guests recovered, recovered=%d, exit=%v", len(recovered), err)
		default:
		}
		if err := stopAt.Err(); err != nil {
			t.Fatal(err)
		}
		machines, err := f.KubectlClient.GetCAPIMachines(stopAt, f.Cluster(), f.ClusterName)
		if err != nil {
			t.Fatalf("reading fixture Machines: %v", err)
		}
		for _, m := range machines {
			if _, alreadyStarted := recovered[m.Name]; alreadyStarted || !stalledMachineEligible(m, f.ClusterName) {
				continue
			}
			if !seen[m.Name] {
				seen[m.Name] = true
				t.Logf("KMS_STALLED_JOIN_AWAITING_STOCK_FAILURE machine=%s uid=%s", m.Name, m.UID)
			}
			for _, a := range m.Status.Addresses {
				ip := net.ParseIP(a.Address)
				if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
					continue
				}
				changed, err := recoverFailedGuest(stopAt, f, client, httpClient, cfg.Host, m, ip.String(), stock, candidate)
				if err != nil {
					t.Fatalf("checking stalled Machine %s: %v", m.Name, err)
				}
				if changed {
					recovered[m.Name] = stalledVM{machineUID: m.UID, providerID: m.Spec.ProviderID}
					t.Logf("KMS_STALLED_JOIN_RECOVERY_STARTED machine=%s uid=%s providerID=%s", m.Name, m.UID, m.Spec.ProviderID)
					break
				}
			}
		}
		if len(recovered) < 2 {
			select {
			case <-stopAt.Done():
				t.Fatal(stopAt.Err())
			case <-time.After(12 * time.Second):
			}
		}
	}
	if err := <-finished; err != nil {
		t.Fatalf("stock upgrade CLI failed after recovery was initiated on both replacements: %v", err)
	}
	return recovered
}

// Give every verified in-place recovery its own JUnit result. CodeBuild omits
// the successful parent test's stdout from its per-test results.
func verifyRecoveredVMs(t *testing.T, f *framework.ClusterE2ETest, stalled map[string]stalledVM, ready map[string]*corev1.Node) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	machines, err := f.KubectlClient.GetCAPIMachines(ctx, f.Cluster(), f.ClusterName)
	if err != nil {
		t.Fatal(err)
	}
	if len(stalled) != 2 || len(ready) != len(stalled) {
		t.Fatalf("expected two stalled VMs and two recovered Nodes, saw %d and %d", len(stalled), len(ready))
	}
	vms := make(map[string]bool)
	for _, node := range ready {
		before, ok := stalled[node.Name]
		if !ok || !strings.EqualFold(before.providerID, node.Spec.ProviderID) {
			t.Fatalf("node %s does not match any stalled VM", node.Name)
		}
		id := strings.TrimPrefix(strings.ToLower(before.providerID), "vsphere://")
		if vms[id] {
			t.Fatalf("duplicate vSphere VM UUID %s", id)
		}
		vms[id] = true
		t.Run(fmt.Sprintf("RecoveredStalledVM_%s_machine-%s_vm-%s_node-%s", node.Name, before.machineUID, id, node.UID), func(t *testing.T) {
			for _, m := range machines {
				owner := metav1.GetControllerOf(&m)
				if m.Name == node.Name && m.UID == before.machineUID && strings.EqualFold(m.Spec.ProviderID, before.providerID) &&
					m.Spec.ClusterName == f.ClusterName && m.DeletionTimestamp == nil && owner != nil && owner.Kind == "KubeadmControlPlane" &&
					m.Status.NodeRef.Name == node.Name {
					return
				}
			}
			t.Fatal("the original stalled Machine and vSphere VM are not bound to the recovered Node")
		})
	}
}

func stalledMachineEligible(m clusterv1.Machine, clusterName string) bool {
	_, controlPlane := m.Labels["cluster.x-k8s.io/control-plane"]
	owner := metav1.GetControllerOf(&m)
	return controlPlane && owner != nil && owner.Kind == "KubeadmControlPlane" &&
		m.Spec.ClusterName == clusterName && m.Labels["cluster.x-k8s.io/cluster-name"] == clusterName &&
		m.UID != "" && m.DeletionTimestamp == nil && m.Status.NodeRef.Name == "" &&
		strings.HasPrefix(m.Spec.Version, "v1.36.") && vsphereID.MatchString(m.Spec.ProviderID)
}

var vsphereID = regexp.MustCompile(`(?i)^vsphere://[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func recoverFailedGuest(ctx context.Context, f *framework.ClusterE2ETest, kube kubernetes.Interface, api *http.Client, clusterEndpoint string, m clusterv1.Machine, ip, stock, candidate string) (bool, error) {
	host := "https://" + net.JoinHostPort(ip, "6443")
	status, body, err := getReadinessBody(ctx, api, host+"/readyz?verbose")
	if err != nil || status != http.StatusInternalServerError || !onlyFixtureKMSUnready(body) {
		return false, nil
	}
	status, body, err = getReadinessBody(ctx, api, host+"/livez")
	if err != nil || status != http.StatusOK || strings.TrimSpace(body) != "ok" {
		return false, nil
	}
	status, body, err = getReadinessBody(ctx, api, strings.TrimRight(clusterEndpoint, "/")+"/readyz")
	if err != nil || status != http.StatusOK || strings.TrimSpace(body) != "ok" {
		return false, nil
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`).MatchString(m.Name) {
		return false, errors.New("unexpected Machine name")
	}
	if _, err := kube.CoreV1().Nodes().Get(ctx, m.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		if err != nil {
			return false, err
		}
		return false, nil
	}
	// Bind the guest address to the same Machine UID immediately before SSH;
	// guest-side hostname and vSphere BIOS UUID checks also guard IP reassignment.
	current, err := f.KubectlClient.GetCAPIMachines(ctx, f.Cluster(), f.ClusterName)
	if err != nil {
		return false, err
	}
	fresh := false
	for _, live := range current {
		if live.UID != m.UID || live.Name != m.Name || live.Spec.ProviderID != m.Spec.ProviderID || !stalledMachineEligible(live, f.ClusterName) {
			continue
		}
		for _, a := range live.Status.Addresses {
			if parsed := net.ParseIP(a.Address); parsed != nil && parsed.String() == ip {
				fresh = true
			}
		}
	}
	if !fresh {
		return false, nil
	}
	ssh := executables.NewLocalExecutablesBuilder().BuildSSHExecutable()
	command := "sudo sheltie <<'EOF'\nset -euo pipefail\n" + fmt.Sprintf("name='%s'\nuuid='%s'\nstock='%s'\ncandidate='%s'\n", m.Name, strings.ToLower(m.Spec.ProviderID[len("vsphere://"):]), stock, candidate) + recoverStalledHost + "\nEOF"
	attempt, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := ssh.RunCommand(attempt, framework.SSHKeyPath, "ec2-user", ip, command)
	if err != nil {
		return false, fmt.Errorf("guest recovery process failed: %w", err)
	}
	switch strings.TrimSpace(out) {
	case "waiting":
		return false, nil
	case "started":
		return true, nil
	default:
		return false, errors.New("unexpected guest recovery response")
	}
}

// The stock bootstrap creates a persistent marker before executing the join and
// disables itself on restart when that marker exists. Archive it only after the
// old service is stopped and the current boot's journal proves the failure.
const recoverStalledHost = `wait_more() { echo waiting; exit 0; }
read -r hostname < /proc/sys/kernel/hostname
[[ $hostname == "$name" || ${hostname%%.*} == "$name" ]] || exit 2
read -r dmi < /sys/class/dmi/id/product_uuid
dmi=${dmi,,}
# SMBIOS readers may display the first three UUID fields in little-endian order.
read -r a b c d e <<< "${dmi//-/ }"
swapped="${a:6:2}${a:4:2}${a:2:2}${a:0:2}-${b:2:2}${b:0:2}-${c:2:2}${c:0:2}-$d-$e"
[[ $uuid == "$dmi" || $uuid == "$swapped" ]] || exit 3
setting() { apiclient get "$1"; }
unit=host-containers@kubeadm-bootstrap.service
# The stock unit uses Restart=always, RestartSec=45. Its own retry sees
# .ran and disables the host container. Never rearm it in the restart gap.
unit_stopped() {
  local state
  state=$(systemctl show -p ActiveState --value "$unit")
  [[ ( $state == inactive || $state == failed ) && $(systemctl show -p MainPID --value "$unit") == 0 ]]
}
unit_stopped || wait_more
[[ $(setting settings.host-containers.kubeadm-bootstrap.enabled) =~ \"enabled\"[[:space:]]*:[[:space:]]*false ]] || wait_more
[[ $(setting settings.kubernetes.standalone-mode) =~ \"standalone-mode\"[[:space:]]*:[[:space:]]*true ]] || wait_more
[[ $(setting settings.host-containers.kubeadm-bootstrap.source) == *\""$stock"\"* ]] || wait_more
[[ ! -S /var/run/kmsplugin/socket.sock ]] || wait_more
# No user data, tokens or raw journal records leave the guest.
if ! journalctl -b -q --no-pager -o short-unix -u "$unit" | (
  declare -A waited=()
  failed=0
  while read -r timestamp hostname source message; do
    [[ $source =~ ^host-containers@kubeadm-bootstrap\[([0-9]+)\]:$ ]] || continue
    pid=${BASH_REMATCH[1]}
    case $message in
      'Waiting for 200: OK on url '*'/readyz') waited[$pid]=1 ;;
      'Error running bootstrapper cmd: error joining controlplane: Timeout occurred while waiting for 200 OK') if [[ ${waited[$pid]:-} == 1 ]]; then failed=1; fi ;;
      'Control plane join completed'|'Bottlerocket bootstrap was successful. Disabled bootstrap container') failed=0 ;;
    esac
  done
  [[ $failed == 1 ]]
); then wait_more; fi
cd /local/host-containers/kubeadm-bootstrap
[[ -f .ran && ! -s .ran && ! -L .ran && ! -e .ran.stock-before-recovery && ! -L .ran.stock-before-recovery && -s user-data ]] || wait_more
# Retain the original marker. A failed dispatch is terminal; do not rearm again.
mv -- .ran .ran.stock-before-recovery
if ! apiclient set "host-containers.kubeadm-bootstrap.source=$candidate" "host-containers.kubeadm-bootstrap.enabled=true" >/dev/null; then
  # Restore the marker only if dispatch demonstrably never enabled a process.
  if unit_stopped && [[ $(setting settings.host-containers.kubeadm-bootstrap.enabled) =~ \"enabled\"[[:space:]]*:[[:space:]]*false && ! -e .ran && ! -L .ran ]]; then
    mv -- .ran.stock-before-recovery .ran
  fi
  exit 4
fi
echo started`

func getReadinessBody(ctx context.Context, client *http.Client, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65*1024))
	if len(b) > 64*1024 {
		return 0, "", errors.New("unexpected readiness response size")
	}
	return resp.StatusCode, string(b), err
}

func onlyFixtureKMSUnready(body string) bool {
	kms := false
	for _, line := range strings.Split(body, "\n") {
		check, failed := strings.CutPrefix(strings.TrimSpace(line), "[-]")
		if !failed {
			continue
		}
		name, _, ok := strings.Cut(check, " failed:")
		if !ok {
			return false
		}
		switch name {
		case "kms-provider-0":
			kms = true
		case "informer-sync":
		default:
			return false
		}
	}
	return kms
}
