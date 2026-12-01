//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/aws/eks-anywhere/internal/pkg/api"
	"github.com/aws/eks-anywhere/pkg/api/v1alpha1"
	"github.com/aws/eks-anywhere/pkg/cluster"
	"github.com/aws/eks-anywhere/pkg/executables"
	"github.com/aws/eks-anywhere/pkg/files"
	"github.com/aws/eks-anywhere/pkg/manifests/bundles"
	releasev1 "github.com/aws/eks-anywhere/release/api/v1alpha1"
	"github.com/aws/eks-anywhere/test/framework"
)

const (
	kmsProvider       = "aws-encryption-provider"
	kmsServiceAccount = "kms-encrypter-decrypter"
	kmsMarker         = "kms-upgrade-marker"
	kmsSocket         = "/var/run/kmsplugin/socket.sock"
)

func TestVSphereKubernetes135To136BottlerocketKMSIRSAEtcdEncryptionUpgrade(t *testing.T) {
	runBottlerocketKMSIRSAUpgrade(t, false)
}

func TestVSphereKubernetes135To136BottlerocketKMSIRSAStackedEtcdUpgrade(t *testing.T) {
	runBottlerocketKMSIRSAUpgrade(t, true)
}

func runBottlerocketKMSIRSAUpgrade(t *testing.T, stacked bool) {
	t.Helper()
	source := kmsTestRelease(t, "v0.26.1", 124)
	target := kmsTestRelease(t, "v0.26.5", 132)
	if os.Getenv("T_KMS_SOCKET") != kmsSocket || os.Getenv("T_KMS_KEY_REGION") == "" {
		t.Fatal("set T_KMS_KEY_REGION and select the /var/run/kmsplugin/socket.sock fixture")
	}
	// Only the final upgrade may use a candidate bundle. Both source stages use the published release.
	t.Setenv(framework.BundlesOverrideVar, "false")
	t.Setenv(framework.CleanupResourcesVar, "true")
	topology := api.WithExternalEtcdTopology(3)
	controlPlanes := 2
	if stacked {
		topology = api.WithStackedEtcdTopology()
		controlPlanes = 3
	}
	fixture := framework.NewClusterE2ETest(t, framework.NewVSphere(t), framework.WithPodIamConfig(),
		framework.WithClusterFiller(api.WithKubernetesVersion(v1alpha1.Kube135), topology,
			api.WithControlPlaneCount(1), api.WithControlPlaneLabel(kmsProvider, "true"), api.WithWorkerNodeCount(2)))
	fixture.OSFamily = v1alpha1.Bottlerocket
	oldCLI := framework.ExecuteWithEksaRelease(source)
	fixture.GenerateClusterConfigForVersion(source.Version, "", oldCLI)
	fixture.UpdateClusterConfig(api.VSphereToConfigFiller(api.WithOsFamilyForAllMachines(v1alpha1.Bottlerocket), api.WithTemplateForAllMachines("")),
		api.ClusterToConfigFiller(func(c *v1alpha1.Cluster) {
			group := c.Spec.WorkerNodeGroupConfigurations[0].DeepCopy()
			group.Name = "second-workers"
			c.Spec.WorkerNodeGroupConfigurations = append(c.Spec.WorkerNodeGroupConfigurations, *group)
		}))
	cleanupCLI := oldCLI
	stage := "source-create"
	var client kubernetes.Interface
	defer func() {
		if t.Failed() {
			t.Logf("KMS_UPGRADE_FAILED_STAGE stage=%s", stage)
			if client != nil {
				logKMSUpgradeHealth(t, fixture, client, stage)
			}
		}
		// A partial create may have only VMs. The framework's registered cleanup also
		// removes VMs owned by this cluster when no kubeconfig exists or CLI deletion fails.
		if _, err := os.Stat(fixture.KubeconfigFilePath()); err == nil {
			fixture.DeleteCluster(cleanupCLI, limitKMSCommand("12m"))
		}
	}()
	fixture.CreateCluster(oldCLI, limitKMSCommand("55m"))
	cfg, err := clientcmd.BuildConfigFromFlags("", fixture.KubeconfigFilePath())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 20 * time.Second
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	client = kubeClient
	stage = "source-provider"
	fixture.PrepareEtcdEncryptionIRSA()
	installIRSAProvider(t, client)
	original := waitForKMSNodes(t, client, "1.35", "1.64.0", 1, nil)

	// Enable encryption on the stock release before scaling to the desired upgrade topology.
	cache := int32(5000)
	timeout := metav1.Duration{Duration: 10 * time.Second}
	fixture.UpdateClusterConfig(api.ClusterToConfigFiller(api.WithEtcdEncryptionFiller(&v1alpha1.KMS{
		Name: "kms-config", SocketListenAddress: "unix://" + kmsSocket, CacheSize: &cache, Timeout: &timeout,
	}, []string{"secrets"})))
	stage = "source-enable-kms"
	t.Log("KMS_UPGRADE_SOURCE_ENCRYPTION_STARTED: single 1.35 control plane and IRSA provider are Ready")
	fixture.UpgradeCluster(oldCLI, framework.WithControlPlaneWaitTimeout("18m"), limitKMSCommand("40m"))
	waitForKMSNodes(t, client, "1.35", "1.64.0", 1, original)
	marker := createKMSMarker(t, client)
	checkKMSMarker(t, fixture, client, marker, source.Version, "1.35", 1, stacked)
	stage = "source-scale"
	t.Log("KMS_UPGRADE_SOURCE_SCALE_STARTED: first 1.35 control plane reads the encrypted marker")
	fixture.UpdateClusterConfig(api.ClusterToConfigFiller(api.WithControlPlaneCount(controlPlanes)))
	fixture.UpgradeCluster(oldCLI, framework.WithControlPlaneWaitTimeout("18m"), limitKMSCommand("35m"))
	previous := waitForKMSNodes(t, client, "1.35", "1.64.0", controlPlanes, nil)
	checkKMSMarker(t, fixture, client, marker, source.Version, "1.35", controlPlanes, stacked)
	t.Logf("KMS_UPGRADE_SOURCE_VERIFIED: %d 1.35 control planes with IRSA providers and an etcd KMS v1 marker", controlPlanes)

	cleanupCLI = framework.ExecuteWithEksaRelease(target)
	opts := []framework.CommandOpt{cleanupCLI, framework.WithControlPlaneWaitTimeout("18m"), framework.WithPerMachineWaitTimeout("12m")}
	targetManifest := target.BundleManifestUrl
	if override := os.Getenv("T_KMS_UPGRADE_BUNDLE"); override != "" {
		override = filepath.Clean(override)
		if override != "bin/local-bundle-release.yaml" {
			t.Fatal("expected the runner's local candidate bundle")
		}
		if _, err := os.Stat(override); err != nil {
			t.Fatal(err)
		}
		opts = append(opts, framework.WithBundlesOverride(override))
		targetManifest = override
	}
	manifest, err := bundles.Read(files.NewReader(), targetManifest)
	if err != nil {
		t.Fatal(err)
	}
	version, err := cluster.GetVersionsBundle(v1alpha1.Kube136, manifest)
	if err != nil {
		t.Fatal(err)
	}
	stockManifest, err := bundles.Read(files.NewReader(), target.BundleManifestUrl)
	if err != nil {
		t.Fatal(err)
	}
	stock, err := cluster.GetVersionsBundle(v1alpha1.Kube136, stockManifest)
	if err != nil {
		t.Fatal(err)
	}
	stockImage := stock.BottleRocketHostContainers.KubeadmBootstrap.URI
	wantImage := version.BottleRocketHostContainers.KubeadmBootstrap.URI
	if wantImage == "" {
		t.Fatal("target bundle contains no Bottlerocket bootstrap image for Kubernetes 1.36")
	}
	// Reuse the lab's release-specific template for both the stock and candidate runs.
	template := filepath.Join("/", os.Getenv("T_VSPHERE_DATACENTER"), "vm", "Templates", version.EksD.Name+"-bottlerocket")
	fixture.UpdateClusterConfig(api.ClusterToConfigFiller(api.WithKubernetesVersion(v1alpha1.Kube136)),
		api.VSphereToConfigFiller(api.WithTemplateForAllMachines(template)))
	stage = "target-upgrade"
	t.Log("KMS_UPGRADE_TARGET_STARTED: upgrading to v0.26.5 / Kubernetes 1.36")
	fixture.UpgradeCluster(append(opts, limitKMSCommand("65m"))...)
	replacements := waitForKMSNodes(t, client, "1.36", "1.68.1", controlPlanes, previous)
	for _, node := range replacements {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		image, err := readKMSJoinImage(ctx, kmsNodeIP(t, node), framework.SSHKeyPath)
		cancel()
		if err != nil {
			t.Fatalf("reading bootstrap image on node %s: %v", node.Name, err)
		}
		if image != wantImage {
			t.Fatalf("node %s bootstrap image %q does not match target bundle %q", node.Name, image, wantImage)
		}
		t.Logf("KMS_UPGRADE_JOIN_IMAGE_VERIFIED node=%s uid=%s image=%s", node.Name, node.UID, image)
		verifyKMSJoinEndpoint(t, client, node, wantImage != stockImage, framework.SSHKeyPath)
	}
	checkKMSMarker(t, fixture, client, marker, target.Version, "1.36", controlPlanes, stacked)
	t.Logf("KMS_UPGRADE_TARGET_VERIFIED: %d replacement 1.36 control planes and the original encrypted marker", controlPlanes)
}

func kmsTestRelease(t *testing.T, version string, number int) *releasev1.EksARelease {
	t.Helper()
	r, err := framework.GetProductionRelease(version)
	if err != nil {
		t.Fatal(err)
	}
	if r.Number != number || !strings.HasSuffix(r.BundleManifestUrl, fmt.Sprintf("/bundles/%d/manifest.yaml", number)) {
		t.Fatalf("unexpected production manifest for %s: release number %d, bundle %s", version, r.Number, r.BundleManifestUrl)
	}
	return r
}

func limitKMSCommand(duration string) framework.CommandOpt {
	return func(binary *string, args *[]string) error {
		*args = append([]string{"--kill-after=90s", duration, *binary}, *args...)
		*binary = "timeout"
		return nil
	}
}

func installIRSAProvider(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: kmsServiceAccount, Annotations: map[string]string{
		"eks.amazonaws.com/role-arn": os.Getenv("T_KMS_IAM_ROLE"), "eks.amazonaws.com/audience": "sts.amazonaws.com",
		"eks.amazonaws.com/sts-regional-endpoints": "true",
	}}}
	if _, err := client.CoreV1().ServiceAccounts("kube-system").Create(ctx, sa, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": kmsProvider}
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8083)}}}
	hostDir := corev1.HostPathDirectoryOrCreate
	pod := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
		ServiceAccountName: kmsServiceAccount, HostNetwork: true, DNSPolicy: corev1.DNSClusterFirstWithHostNet,
		NodeSelector: map[string]string{kmsProvider: "true"},
		Tolerations:  []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Containers: []corev1.Container{{Name: kmsProvider, Image: os.Getenv("T_KMS_IMAGE"),
			Command:       []string{"/aws-encryption-provider", "--key=" + os.Getenv("T_KMS_KEY_ARN"), "--region=" + os.Getenv("T_KMS_KEY_REGION"), "--listen=" + kmsSocket, "--health-port=:8083"},
			Env:           []corev1.EnvVar{{Name: "AWS_EC2_METADATA_DISABLED", Value: "true"}},
			LivenessProbe: probe, ReadinessProbe: probe.DeepCopy(),
			VolumeMounts: []corev1.VolumeMount{{Name: "kms-socket", MountPath: filepath.Dir(kmsSocket)}},
		}},
		Volumes: []corev1.Volume{{Name: "kms-socket", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: filepath.Dir(kmsSocket), Type: &hostDir}}}},
	}}
	// The webhook has failurePolicy Ignore. Wait for a real admission to inject its token before creating the DaemonSet.
	err := wait.PollUntilContextCancel(ctx, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		p, err := client.CoreV1().Pods("kube-system").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kms-webhook-probe"}, Spec: pod.Spec}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err == nil && hasIRSA(p), nil
	})
	if err != nil {
		t.Fatalf("timed out waiting for IRSA webhook to inject the KMS service account: %v", err)
	}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: kmsProvider}, Spec: appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: pod}}
	if _, err := client.AppsV1().DaemonSets("kube-system").Create(ctx, ds, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func hasIRSA(p *corev1.Pod) bool {
	if p.Spec.ServiceAccountName != kmsServiceAccount {
		return false
	}
	role, tokenFile := "", ""
	container := p.Spec.Containers[0]
	for _, env := range container.Env {
		switch env.Name {
		case "AWS_ROLE_ARN":
			role = env.Value
		case "AWS_WEB_IDENTITY_TOKEN_FILE":
			tokenFile = env.Value
		}
	}
	if role != os.Getenv("T_KMS_IAM_ROLE") || tokenFile == "" {
		return false
	}
	for _, v := range p.Spec.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, projection := range v.Projected.Sources {
			token := projection.ServiceAccountToken
			if token == nil || token.Audience != "sts.amazonaws.com" {
				continue
			}
			for _, mount := range container.VolumeMounts {
				if mount.Name == v.Name && filepath.Join(mount.MountPath, token.Path) == tokenFile {
					return true
				}
			}
		}
	}
	return false
}

func waitForKMSNodes(t *testing.T, client kubernetes.Interface, minor, osVersion string, count int, previous map[string]*corev1.Node) map[string]*corev1.Node {
	t.Helper()
	var ids map[string]*corev1.Node
	var last string
	wantOS := "Bottlerocket OS " + osVersion + " "
	err := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, 8*time.Minute, true, func(ctx context.Context) (bool, error) {
		nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
		if err != nil {
			last = err.Error()
			return false, nil
		}
		pods, err := client.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "app=" + kmsProvider})
		if err != nil {
			last = err.Error()
			return false, nil
		}
		providers := map[string]bool{}
		for _, p := range pods.Items {
			if p.DeletionTimestamp == nil && hasIRSA(&p) {
				for _, c := range p.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
						providers[p.Spec.NodeName] = true
					}
				}
			}
		}
		ids = map[string]*corev1.Node{}
		for i := range nodes.Items {
			n := &nodes.Items[i]
			id := string(n.UID)
			image := n.Status.NodeInfo
			if !strings.HasPrefix(image.KubeletVersion, "v"+minor+".") || !strings.HasPrefix(image.OSImage, wantOS) {
				last = fmt.Sprintf("%s reported kubelet %s, OS %s", n.Name, image.KubeletVersion, image.OSImage)
				return false, nil
			}
			if id == "" || previous[id] != nil || n.DeletionTimestamp != nil || n.Labels[kmsProvider] != "true" || !providers[n.Name] {
				continue
			}
			for _, c := range n.Status.Conditions {
				if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
					ids[id] = n
				}
			}
		}
		last = fmt.Sprintf("control planes=%d, ready IRSA provider nodes=%d, matching Ready nodes=%d", len(nodes.Items), len(providers), len(ids))
		return len(nodes.Items) == count && len(ids) == count && len(providers) == count, nil
	})
	if err != nil {
		t.Fatalf("waiting for %d Kubernetes %s / Bottlerocket %s control planes: %s: %v", count, minor, osVersion, last, err)
	}
	for _, node := range ids {
		t.Logf("KMS control plane Ready node=%s uid=%s kubelet=%s providerReady=true", node.Name, node.UID, node.Status.NodeInfo.KubeletVersion)
	}
	return ids
}

func kmsNodeIP(t *testing.T, node *corev1.Node) string {
	t.Helper()
	for _, a := range node.Status.Addresses {
		if a.Type == corev1.NodeInternalIP && net.ParseIP(a.Address) != nil {
			return a.Address
		}
	}
	t.Fatalf("control plane %s has no InternalIP", node.Name)
	return ""
}

func readKMSJoinImage(ctx context.Context, address, keyPath string) (string, error) {
	// The other host-container settings may contain bootstrap user data. Request only the image source.
	const command = `sudo sheltie <<'EOF'
exec apiclient get settings.host-containers.kubeadm-bootstrap.source
EOF`
	ssh := executables.NewLocalExecutablesBuilder().BuildSSHExecutable()
	out, err := ssh.RunCommand(ctx, keyPath, "ec2-user", address, command)
	if err != nil {
		return "", err
	}
	var settings map[string]interface{}
	if err := json.Unmarshal([]byte(out), &settings); err != nil {
		return "", err
	}
	image, found, err := unstructured.NestedString(settings, "settings", "host-containers", "kubeadm-bootstrap", "source")
	if err != nil || !found || image == "" {
		return "", fmt.Errorf("Bottlerocket did not report the kubeadm-bootstrap source")
	}
	return image, nil
}

func verifyKMSJoinEndpoint(t *testing.T, client kubernetes.Interface, node *corev1.Node, candidate bool, keyPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ns := client.CoreV1().Pods("kube-system")
	mirror, err := ns.Get(ctx, "kube-apiserver-"+node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Kubeadm 1.36 writes the same control-plane LocalAPIEndpoint to its bootstrap
	// kubeconfig and this static pod annotation. The annotation survives bootstrap cleanup.
	endpoint, err := netip.ParseAddrPort(mirror.Annotations["kubeadm.kubernetes.io/kube-apiserver.advertise-address.endpoint"])
	if err != nil || endpoint.Port() == 0 || endpoint.Addr().Zone() != "" || mirror.Spec.NodeName != node.Name || mirror.Annotations[corev1.MirrorPodAnnotationKey] == "" {
		t.Fatalf("missing valid kubeadm endpoint on the API server mirror pod for %s", node.Name)
	}
	want := "https://" + endpoint.String()
	ssh := executables.NewLocalExecutablesBuilder().BuildSSHExecutable()
	address := kmsNodeIP(t, node)
	out, err := ssh.RunCommand(ctx, keyPath, "ec2-user", address, `sudo sheltie <<'EOF'
set -euo pipefail
want='`+want+`'
# Read only the server field from these single-cluster kubeconfigs.
matches_server() {
  local key value more count=0
  while read -r key value more; do
    [[ $key == server: ]] || continue
    [[ -z $more && ( $value == "$want" || $value == "\"$want\"" ) ]] || return 1
    ((count+=1))
  done < "$1"
  [[ $count == 1 ]]
}
pid=$(systemctl show -p MainPID --value kubelet.service)
config=
while IFS= read -r -d '' arg; do
  case $arg in
    --kubeconfig) IFS= read -r -d '' config ;;
    --kubeconfig=*) config=${arg#--kubeconfig=} ;;
  esac
done < "/proc/$pid/cmdline"
[[ $config == /etc/kubernetes/kubelet/kubeconfig ]] || { echo 'unexpected active kubelet configuration' >&2; exit 1; }
matches_server /etc/kubernetes/kubelet/kubeconfig || { echo 'effective kubelet endpoint mismatch' >&2; exit 1; }
if test -e /var/lib/kubeadm/bootstrap-kubelet.conf; then
  matches_server /var/lib/kubeadm/bootstrap-kubelet.conf || { echo 'kubeadm bootstrap endpoint mismatch' >&2; exit 1; }
  echo verified
else
  echo unavailable
fi
exec apiclient get settings.kubernetes.api-server
EOF`)
	if err != nil {
		t.Fatalf("checking kubelet configuration on %s: %v", node.Name, err)
	}
	bootstrap, raw, found := strings.Cut(out, "\n")
	var host struct {
		Settings struct {
			Kubernetes struct {
				Server string `json:"api-server"`
			}
		}
	}
	if !found || (bootstrap != "verified" && bootstrap != "unavailable") || json.Unmarshal([]byte(raw), &host) != nil || host.Settings.Kubernetes.Server != want {
		t.Fatalf("Bottlerocket did not report the kubeadm-selected API endpoint on %s", node.Name)
	}
	t.Logf("KMS_UPGRADE_JOIN_ENDPOINT_VERIFIED node=%s uid=%s hostSetting=verified activeKubeletConfig=verified originalBootstrapConfig=%s", node.Name, node.UID, bootstrap)

	// The kubelet can register even when the final kubeadm join fails. A retry can
	// also disable the bootstrap container simply because the first attempt held
	// the lock. Check the completion marker and the setting on each replacement.
	out, err = ssh.RunCommand(ctx, keyPath, "ec2-user", address, `sudo sheltie <<'EOF'
candidate=`+strconv.FormatBool(candidate)+`
set -euo pipefail
enabled=$(apiclient get settings.host-containers.kubeadm-bootstrap.enabled)
[[ $enabled =~ \"enabled\"[[:space:]]*:[[:space:]]*false ]] || { echo 'bootstrap container is still enabled' >&2; exit 1; }

# Bottlerocket's native short-unix format works without journalctl message filtering.
# Match messages inside the host. Only fixed labels, timestamps and PIDs leave it.
journalctl -b -u host-containers@kubeadm-bootstrap.service -q --no-pager -o short-unix | (
  declare -A event_time event_pid
  while read -r timestamp hostname source message; do
    [[ $timestamp =~ ^([0-9]{10})\.([0-9]{6})$ ]] || continue
    usec=${BASH_REMATCH[1]}${BASH_REMATCH[2]}
    [[ $source =~ ^host-containers@kubeadm-bootstrap\[([0-9]+)\]:$ ]] || continue
    pid=${BASH_REMATCH[1]}
    case $message in
      'Local KMS provider is pending; using the ready discovery API for kubelet registration') label=fallback ;;
      'Restoring the kubeadm-selected kubelet endpoint'|'Local API is ready; restoring the kubeadm-selected kubelet endpoint') label=restore ;;
      'Control plane join completed') label=completed ;;
      'Bottlerocket bootstrap was successful. Disabled bootstrap container')
        [[ $candidate == false ]] || continue
        label=completed ;;
      *) continue ;;
    esac
    event_time[$label]=$usec
    event_pid[$label]=$pid
  done
  [[ -n ${event_pid[completed]:-} ]] || { echo 'missing successful control-plane join' >&2; exit 1; }
  if [[ -n ${event_pid[fallback]:-} ]]; then
    [[ ${event_pid[fallback]} == "${event_pid[restore]:-}" && ${event_pid[fallback]} == "${event_pid[completed]}" ]] || {
      echo 'fallback, restore, and completed join did not come from one bootstrap process' >&2; exit 1;
    }
    (( event_time[fallback] < event_time[restore] && event_time[restore] < event_time[completed] )) || {
      echo 'unexpected fallback, restore, and completed join order' >&2; exit 1;
    }
  fi
  for label in fallback restore completed; do
    if [[ -n ${event_pid[$label]:-} ]]; then
      printf '%s epochUsec=%s pid=%s\n' "$label" "${event_time[$label]}" "${event_pid[$label]}"
    fi
  done
)
EOF`)
	if err != nil {
		t.Fatalf("verifying completed bootstrap on %s: %v", node.Name, err)
	}
	t.Logf("KMS_UPGRADE_JOIN_COMPLETED node=%s uid=%s bootstrapEnabled=false\n%s", node.Name, node.UID, strings.TrimSpace(out))
	pods, err := ns.List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node.Name, LabelSelector: "app=" + kmsProvider})
	if err != nil {
		t.Logf("KMS_UPGRADE_JOIN_PROVIDER node=%s startedAt=unavailable", node.Name)
		return
	}
	for _, p := range pods.Items {
		owner := metav1.GetControllerOf(&p)
		if p.DeletionTimestamp != nil || owner == nil || owner.Kind != "DaemonSet" || owner.Name != kmsProvider || !hasIRSA(&p) {
			continue
		}
		for _, c := range p.Status.ContainerStatuses {
			if c.Name == kmsProvider && c.State.Running != nil && !c.State.Running.StartedAt.IsZero() {
				t.Logf("KMS_UPGRADE_JOIN_PROVIDER node=%s podUID=%s daemonSetUID=%s startedAt=%s restarts=%d", node.Name, p.UID, owner.UID, c.State.Running.StartedAt.UTC().Format(time.RFC3339), c.RestartCount)
				return
			}
		}
	}
	t.Logf("KMS_UPGRADE_JOIN_PROVIDER node=%s startedAt=unavailable", node.Name)
}

func createKMSMarker(t *testing.T, client kubernetes.Interface) *corev1.Secret {
	t.Helper()
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	s, err := client.CoreV1().Secrets("default").Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: kmsMarker}, Data: map[string][]byte{"marker": []byte(hex.EncodeToString(value))}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checkKMSMarker(t *testing.T, f *framework.ClusterE2ETest, client kubernetes.Interface, want *corev1.Secret, release, minor string, count int, stacked bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	live := f.GetEKSACluster()
	if live.Spec.EksaVersion == nil || string(*live.Spec.EksaVersion) != release || string(live.Spec.KubernetesVersion) != minor {
		t.Fatalf("live cluster does not have EKS-A %s and Kubernetes %s", release, minor)
	}
	if (live.Spec.ExternalEtcdConfiguration == nil) != stacked {
		t.Fatalf("unexpected live etcd configuration for Kubernetes %s (expected stacked=%t)", minor, stacked)
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes.Items) != count {
		t.Fatalf("expected %d control planes, found %d", count, len(nodes.Items))
	}
	for _, n := range nodes.Items {
		address := kmsNodeIP(t, &n)
		endpoint := "--server=https://" + net.JoinHostPort(address, "6443")
		args := []string{"--kubeconfig", f.KubeconfigFilePath(), endpoint, "--request-timeout=10s"}
		out, err := f.KubectlClient.ExecuteCommand(ctx, append(args, "get", "--raw", "/readyz")...)
		if err != nil || strings.TrimSpace(out.String()) != "ok" {
			t.Fatalf("%s API server readiness: %s %v", n.Name, out.String(), err)
		}
		out, err = f.KubectlClient.ExecuteCommand(ctx, append(args, "get", "--raw", "/api/v1/namespaces/default/secrets/"+kmsMarker)...)
		if err != nil {
			t.Fatalf("%s API server reading marker: %v", n.Name, err)
		}
		var fromNode corev1.Secret
		if err := json.Unmarshal(out.Bytes(), &fromNode); err != nil || fromNode.UID != want.UID || !bytes.Equal(fromNode.Data["marker"], want.Data["marker"]) {
			t.Fatalf("%s API server failed to read the original marker", n.Name)
		}
		t.Logf("%s Ready; %s, %s, KMS marker readable", n.Name, n.Status.NodeInfo.KubeletVersion, n.Status.NodeInfo.OSImage)
		if stacked {
			subtest := fmt.Sprintf("stacked-%s-%d-voters/%s", minor, count, n.Name)
			if !t.Run(subtest, func(t *testing.T) {
				checkStackedKMSMember(t, ctx, f, client, n.Name, want, count)
			}) {
				t.FailNow()
			}
		}
	}
	s, err := client.CoreV1().Secrets("default").Get(ctx, kmsMarker, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s.UID != want.UID || !bytes.Equal(s.Data["marker"], want.Data["marker"]) {
		t.Fatal("KMS marker UID or contents changed")
	}
	if stacked {
		return
	}
	machines, err := f.KubectlClient.GetCAPIMachines(ctx, f.Cluster(), f.ClusterName)
	if err != nil {
		t.Fatal(err)
	}
	// Use the etcdctl inside the running Bottlerocket etcd container. Read only this fixture's test key.
	const readMarker = `sudo sheltie <<'EOF'
set -euo pipefail
containers=$(ctr -n k8s.io c ls)
tasks=$(ctr -n k8s.io t ls)
etcd=
while read -r id image runtime; do
  case $image in */etcd-io/etcd:*|*/etcd-io/etcd@*) ;; *) continue ;; esac
  while read -r task pid state; do
    [[ $id == "$task" && $state == RUNNING ]] || continue
    [[ -z $etcd ]] || { echo 'multiple running etcd containers' >&2; exit 1; }
    etcd=$id
  done <<< "$tasks"
done <<< "$containers"
[[ -n $etcd ]] || { echo 'no running etcd container' >&2; exit 1; }
exec ctr -n k8s.io t exec --exec-id "kms-marker-$$" "$etcd" etcdctl --command-timeout=10s --cacert=/var/lib/etcd/pki/ca.crt --cert=/var/lib/etcd/pki/server.crt --key=/var/lib/etcd/pki/server.key get /registry/secrets/default/kms-upgrade-marker -w json
EOF`
	ssh := executables.NewLocalExecutablesBuilder().BuildSSHExecutable()
	for _, m := range machines {
		if _, ok := m.Labels["cluster.x-k8s.io/etcd-cluster"]; !ok || m.DeletionTimestamp != nil {
			continue
		}
		for _, addr := range m.Status.Addresses {
			if net.ParseIP(addr.Address) == nil {
				continue
			}
			raw, err := ssh.RunCommand(ctx, framework.SSHKeyPath, "ec2-user", addr.Address, readMarker)
			if err != nil {
				t.Fatal(err)
			}
			checkKMSCiphertext(t, []byte(raw), want)
			return
		}
	}
	t.Fatal("no external etcd Machine with an IP address")
}

func checkKMSCiphertext(t *testing.T, raw []byte, want *corev1.Secret) {
	t.Helper()
	var response struct {
		KVs []struct{ Key, Value []byte } `json:"kvs"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decoding etcd marker response: %v", err)
	}
	prefix := []byte("k8s:enc:kms:v1:kms-config:")
	if len(response.KVs) != 1 || string(response.KVs[0].Key) != "/registry/secrets/default/"+kmsMarker {
		t.Fatal("expected exactly one marker record in etcd")
	}
	value := response.KVs[0].Value
	if !bytes.HasPrefix(value, prefix) || len(value) <= len(prefix) || bytes.Contains(value, want.Data["marker"]) {
		t.Fatal("expected the marker to be stored under the KMS v1 provider prefix")
	}
}

func checkStackedKMSMember(t *testing.T, ctx context.Context, f *framework.ClusterE2ETest, client kubernetes.Interface, node string, marker *corev1.Secret, count int) {
	t.Helper()
	args := verifyStackedVoters(t, ctx, f, client, node, count)
	out, err := f.KubectlClient.ExecuteCommand(ctx, append(args, "get", "/registry/secrets/default/"+kmsMarker)...)
	if err != nil {
		t.Fatalf("reading encrypted marker from local etcd on %s: %v", node, err)
	}
	checkKMSCiphertext(t, out.Bytes(), marker)
	t.Logf("KMS_STACKED_ETCD_VERIFIED node=%s voters=%d encryptedMarker=true", node, count)
}

func verifyStackedVoters(t *testing.T, ctx context.Context, f *framework.ClusterE2ETest, client kubernetes.Interface, node string, count int) []string {
	t.Helper()
	etcdPod, err := client.CoreV1().Pods("kube-system").Get(ctx, "etcd-"+node, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if etcdPod.Spec.NodeName != node || etcdPod.Annotations[corev1.MirrorPodAnnotationKey] == "" {
		t.Fatalf("expected a local etcd static pod on %s", node)
	}
	// Use kubeadm's healthcheck client from the same mount as its configured etcd CA.
	var ca string
	for _, c := range etcdPod.Spec.Containers {
		if c.Name == "etcd" {
			for _, arg := range append(c.Command, c.Args...) {
				if path, ok := strings.CutPrefix(arg, "--trusted-ca-file="); ok {
					ca = path
				}
			}
		}
	}
	if !filepath.IsAbs(ca) {
		t.Fatalf("etcd static pod on %s does not specify a trusted CA file", node)
	}
	dir := filepath.Dir(ca)
	args := []string{"--kubeconfig", f.KubeconfigFilePath(), "-n", "kube-system", "exec", etcdPod.Name, "-c", "etcd", "--",
		"etcdctl", "--endpoints=https://127.0.0.1:2379", "--command-timeout=10s", "--cacert=" + ca,
		"--cert=" + filepath.Join(dir, "healthcheck-client.crt"), "--key=" + filepath.Join(dir, "healthcheck-client.key"), "-w", "json"}
	out, err := f.KubectlClient.ExecuteCommand(ctx, append(args, "member", "list")...)
	if err != nil {
		t.Fatalf("reading etcd membership on %s: %v", node, err)
	}
	var membership struct {
		Members []struct {
			Name      string `json:"name"`
			IsLearner bool   `json:"isLearner"`
		} `json:"members"`
	}
	if err := json.Unmarshal(out.Bytes(), &membership); err != nil {
		t.Fatalf("decoding etcd members on %s: %v", node, err)
	}
	if len(membership.Members) != count {
		t.Fatalf("etcd on %s reports %d members, want %d", node, len(membership.Members), count)
	}
	for _, member := range membership.Members {
		if member.Name == "" || member.IsLearner {
			t.Fatalf("etcd on %s reports an unstarted member or learner", node)
		}
	}
	return args
}

func logKMSUpgradeHealth(t *testing.T, f *framework.ClusterE2ETest, client kubernetes.Interface, stage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pods, err := client.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "app=" + kmsProvider})
	if err != nil {
		t.Logf("unable to inspect KMS provider pods: %v", err)
	} else {
		for _, p := range pods.Items {
			for _, c := range p.Status.ContainerStatuses {
				reason := ""
				if c.State.Waiting != nil {
					reason = c.State.Waiting.Reason
				} else if c.State.Terminated != nil {
					reason = c.State.Terminated.Reason
				}
				t.Logf("KMS provider node=%s phase=%s ready=%t irsa=%t restarts=%d reason=%s", p.Spec.NodeName, p.Status.Phase, c.Ready, hasIRSA(&p), c.RestartCount, reason)
			}
		}
	}
	machines, err := f.KubectlClient.GetCAPIMachines(ctx, f.Cluster(), f.ClusterName)
	if err != nil {
		t.Logf("unable to inspect rollout Machines: %v", err)
		return
	}
	for _, m := range machines {
		if _, ok := m.Labels["cluster.x-k8s.io/control-plane"]; !ok {
			continue
		}
		t.Logf("rollout Machine %s version=%s nodeRef=%s stage=%s phase=%s deleting=%t", m.Name, m.Spec.Version, m.Status.NodeRef.Name, stage, m.Status.Phase, m.DeletionTimestamp != nil)
		for _, c := range m.Status.Conditions {
			t.Logf("rollout Machine %s condition=%s status=%s reason=%s", m.Name, c.Type, c.Status, c.Reason)
		}
		if d := m.Status.Deletion; d != nil {
			t.Logf("rollout Machine %s drainStarted=%t volumeDetachStarted=%t", m.Name, !d.NodeDrainStartTime.IsZero(), !d.WaitForNodeVolumeDetachStartTime.IsZero())
		}
	}
	for _, m := range machines {
		if _, ok := m.Labels["cluster.x-k8s.io/control-plane"]; !ok {
			continue
		}
		for _, addr := range m.Status.Addresses {
			if net.ParseIP(addr.Address) == nil {
				continue
			}
			for _, path := range []string{"/version", "/livez?verbose", "/readyz?verbose"} {
				out, err := f.KubectlClient.ExecuteCommand(ctx, "--kubeconfig", f.KubeconfigFilePath(), "--request-timeout=4s", "--server=https://"+net.JoinHostPort(addr.Address, "6443"), "get", "--raw", path)
				t.Logf("rollout Machine %s %s: %s %v", m.Name, path, strings.TrimSpace(out.String()), err)
			}
			sshCtx, stop := context.WithTimeout(ctx, 8*time.Second)
			image, err := readKMSJoinImage(sshCtx, addr.Address, framework.SSHKeyPath)
			if err != nil {
				t.Logf("rollout Machine %s bootstrap image unavailable: %v", m.Name, err)
			} else {
				t.Logf("rollout Machine %s bootstrap image: %s", m.Name, image)
			}
			const observation = `sudo sheltie <<'EOF'
set -euo pipefail
if test -S /var/run/kmsplugin/socket.sock; then echo "KMS socket present"; else echo "KMS socket absent"; fi
journalctl -b -u host-containers@kubeadm-bootstrap.service -q --no-pager -o cat | {
  ready=0 live=0 secrets=0 unhealthy=0
  while IFS= read -r line; do
    case $line in
      *'check failed at'*readyz*) ((ready+=1)) ;;
      *'check failed at'*livez*) ((live+=1)) ;;
      *'cache is not ready'*'resource="secrets"'*) ((secrets+=1)) ;;
      *'kube-apiserver is not healthy'*) ((unhealthy+=1)) ;;
    esac
  done
  printf 'bootstrap journal: readyzFailures=%d livezFailures=%d secretCacheErrors=%d unhealthyAPIServer=%d\n' "$ready" "$live" "$secrets" "$unhealthy"
}
EOF`
			ssh := executables.NewLocalExecutablesBuilder().BuildSSHExecutable()
			out, err := ssh.RunCommand(sshCtx, framework.SSHKeyPath, "ec2-user", addr.Address, observation)
			stop()
			t.Logf("rollout Machine %s bootstrap observations: %s %v", m.Name, strings.TrimSpace(out), err)
			break
		}
	}
}
