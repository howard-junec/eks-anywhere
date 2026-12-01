//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/aws/eks-anywhere/internal/pkg/api"
	"github.com/aws/eks-anywhere/pkg/api/v1alpha1"
	"github.com/aws/eks-anywhere/pkg/cluster"
	"github.com/aws/eks-anywhere/pkg/files"
	"github.com/aws/eks-anywhere/pkg/manifests/bundles"
	releasev1 "github.com/aws/eks-anywhere/release/api/v1alpha1"
	"github.com/aws/eks-anywhere/test/framework"
)

func TestVSphereKubernetes135To136BottlerocketStackedEtcdUpgrade(t *testing.T) {
	source := kmsTestRelease(t, "v0.26.1", 124)
	target := kmsTestRelease(t, "v0.26.5", 132)
	const candidateBundle = "bin/local-bundle-release.yaml"
	readBundle := func(path string, k v1alpha1.KubernetesVersion) *releasev1.VersionsBundle {
		manifest, err := bundles.Read(files.NewReader(), path)
		if err != nil {
			t.Fatal(err)
		}
		v, err := cluster.GetVersionsBundle(k, manifest)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	src := readBundle(source.BundleManifestUrl, v1alpha1.Kube135)
	dst := readBundle(candidateBundle, v1alpha1.Kube136)
	stock := readBundle(target.BundleManifestUrl, v1alpha1.Kube136)
	if dst.BottleRocketHostContainers.KubeadmBootstrap.URI == stock.BottleRocketHostContainers.KubeadmBootstrap.URI || dst.BottleRocketHostContainers.KubeadmBootstrap.ImageDigest == stock.BottleRocketHostContainers.KubeadmBootstrap.ImageDigest || dst.BottleRocketHostContainers.KubeadmBootstrap.ImageDigest == "" {
		t.Fatal("expected a distinct, digest-verified candidate bootstrap image for the target release")
	}
	t.Setenv(framework.BundlesOverrideVar, "false")
	t.Setenv(framework.CleanupResourcesVar, "true")
	f := framework.NewClusterE2ETest(t, framework.NewVSphere(t), framework.WithClusterFiller(api.WithStackedEtcdTopology(), api.WithKubernetesVersion(v1alpha1.Kube135), api.WithControlPlaneCount(3), api.WithWorkerNodeCount(1)))
	f.OSFamily = v1alpha1.Bottlerocket
	oldCLI := framework.ExecuteWithEksaRelease(source)
	f.GenerateClusterConfigForVersion(source.Version, "", oldCLI)
	key := filepath.Join(t.TempDir(), "node-readback")
	if err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).Run(); err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	m := f.ClusterConfig.VSphereMachineConfigs[f.ClusterConfig.Cluster.Spec.ControlPlaneConfiguration.MachineGroupRef.Name]
	if m == nil || len(m.Spec.Users) == 0 {
		t.Fatal("missing control plane OS user")
	}
	m.Spec.Users[0].SshAuthorizedKeys = append([]string{strings.TrimSpace(string(pub))}, m.Spec.Users[0].SshAuthorizedKeys...)
	setTemplate := func(v *releasev1.VersionsBundle) api.ClusterConfigFiller {
		return api.VSphereToConfigFiller(api.WithOsFamilyForAllMachines(v1alpha1.Bottlerocket), api.WithTemplateForAllMachines(filepath.Join("/", os.Getenv("T_VSPHERE_DATACENTER"), "vm", "Templates", v.EksD.Name+"-bottlerocket")))
	}
	f.UpdateClusterConfig(api.VSphereToConfigFiller(api.WithOsFamilyForAllMachines(v1alpha1.Bottlerocket), api.WithTemplateForAllMachines("")))
	cleanup := oldCLI
	defer func() {
		if _, err := os.Stat(f.KubeconfigFilePath()); err == nil {
			f.DeleteCluster(cleanup, limitKMSCommand("15m"))
		}
	}()
	f.CreateCluster(oldCLI, limitKMSCommand("60m"))
	cfg, err := clientcmd.BuildConfigFromFlags("", f.KubeconfigFilePath())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 20 * time.Second
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	marker, err := client.CoreV1().ConfigMaps("default").Create(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "upgrade-marker-"}, Data: map[string]string{"cluster": f.ClusterName}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	old := checkPlainStackedNodes(t, f, client, key, source.Version, "1.35", src.BottleRocketHostContainers.KubeadmBootstrap.URI, marker, nil)
	cleanup = framework.ExecuteWithEksaRelease(target)
	f.UpdateClusterConfig(api.ClusterToConfigFiller(api.WithKubernetesVersion(v1alpha1.Kube136)), setTemplate(dst))
	f.UpgradeCluster(cleanup, framework.WithBundlesOverride(candidateBundle), framework.WithControlPlaneWaitTimeout("35m"), framework.WithPerMachineWaitTimeout("15m"), limitKMSCommand("75m"))
	checkPlainStackedNodes(t, f, client, key, target.Version, "1.36", dst.BottleRocketHostContainers.KubeadmBootstrap.URI, marker, old)
}

func checkPlainStackedNodes(t *testing.T, f *framework.ClusterE2ETest, client kubernetes.Interface, key, release, minor, image string, want *v1.ConfigMap, old map[string]bool) map[string]bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	live := f.GetEKSACluster().Spec
	if live.EksaVersion == nil || string(*live.EksaVersion) != release || string(live.KubernetesVersion) != minor || live.ControlPlaneConfiguration.Count != 3 || live.ExternalEtcdConfiguration != nil || live.EtcdEncryption != nil || live.PodIAMConfig != nil {
		t.Fatalf("expected three stacked control planes on %s / %s with default encryption and no IRSA", release, minor)
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes.Items) != 3 {
		t.Fatalf("want 3 control planes, found %d", len(nodes.Items))
	}
	seen := map[string]bool{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		uid := string(n.UID)
		if !t.Run(fmt.Sprintf("stacked-%s-3-voters/%s", minor, n.Name), func(t *testing.T) {
			ready := false
			for _, c := range n.Status.Conditions {
				if c.Type == v1.NodeReady && c.Status == v1.ConditionTrue {
					ready = true
				}
			}
			if !ready || uid == "" || old[uid] || seen[uid] || n.DeletionTimestamp != nil || !strings.HasPrefix(n.Status.NodeInfo.KubeletVersion, "v"+minor+".") || !strings.HasPrefix(n.Status.NodeInfo.OSImage, "Bottlerocket OS ") {
				t.Fatalf("unexpected Ready/version/UID on %s", n.Name)
			}
			ip := kmsNodeIP(t, n)
			got, err := readKMSJoinImage(ctx, ip, key)
			if err != nil || got != image {
				t.Fatalf("bootstrap image on %s: got %q, wanted %q: %v", n.Name, got, image, err)
			}
			verifyStackedVoters(t, ctx, f, client, n.Name, 3)
			args := []string{"--kubeconfig", f.KubeconfigFilePath(), "--server=https://" + net.JoinHostPort(ip, "6443"), "--request-timeout=10s"}
			out, err := f.KubectlClient.ExecuteCommand(ctx, append(args, "get", "--raw", "/readyz")...)
			if err != nil || strings.TrimSpace(out.String()) != "ok" {
				t.Fatalf("API readiness on %s: %v", n.Name, err)
			}
			out, err = f.KubectlClient.ExecuteCommand(ctx, append(args, "get", "--raw", "/api/v1/namespaces/default/configmaps/"+want.Name)...)
			if err != nil {
				t.Fatal(err)
			}
			var actual v1.ConfigMap
			if err := json.Unmarshal(out.Bytes(), &actual); err != nil || actual.UID != want.UID || actual.Data["cluster"] != want.Data["cluster"] {
				t.Fatalf("original ConfigMap missing or changed on %s", n.Name)
			}
			if old != nil {
				verifyKMSJoinEndpoint(t, client, n, true, key)
			}
		}) {
			t.FailNow()
		}
		seen[uid] = true
	}
	return seen
}
