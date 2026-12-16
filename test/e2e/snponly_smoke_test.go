//go:build e2e && (tinkerbell || all_providers)

package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	corev1 "k8s.io/api/core/v1"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/aws/eks-anywhere/internal/pkg/api"
	"github.com/aws/eks-anywhere/pkg/api/v1alpha1"
	"github.com/aws/eks-anywhere/pkg/cluster"
	"github.com/aws/eks-anywhere/pkg/constants"
	"github.com/aws/eks-anywhere/pkg/executables"
	release "github.com/aws/eks-anywhere/release/api/v1alpha1"
	"github.com/aws/eks-anywhere/test/framework"
)

const bootFile = "snponly-x86_64.efi"

func TestTinkerbellKubernetes137UbuntuSnponlyRegistryMirror(t *testing.T) {
	if os.Getenv("EKSA_SGX_SMOKE") != "1" {
		t.Skip("requires the standalone physical smoke build")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	image := os.Getenv("EXPECTED_TINKERBELL_BUNDLE_IMAGE")
	allowed := strings.Split(os.Getenv("EXPECTED_TINKERBELL_RUNTIME_DIGESTS"), ",")
	if image == "" || len(allowed[0]) == 0 || os.Getenv(framework.BundlesOverrideVar) != "true" {
		t.Fatal("candidate mirror and bundle override are required")
	}
	registry, _, ok := strings.Cut(image, "/")
	if !ok {
		t.Fatal("candidate image is missing its registry")
	}
	const bundlePath = "bin/local-bundle-release.yaml"
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != os.Getenv("SGX_BASE_BUNDLE_SHA256") {
		t.Fatal("test runner received a different base bundle")
	}
	var bundle release.Bundles
	if err := yaml.Unmarshal(data, &bundle); err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range bundle.Spec.VersionsBundles {
		v := &bundle.Spec.VersionsBundles[i]
		if v.KubeVersion == "1.37" {
			v.Tinkerbell.TinkerbellStack.Boots.URI = image
			v.Tinkerbell.TinkerbellStack.Boots.ImageDigest = allowed[0]
			found = true
		}
	}
	if !found {
		t.Fatal("candidate base bundle lacks Kubernetes 1.37")
	}
	data, err = yaml.Marshal(&bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(bundlePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	writeSmokeStage(t, "bundle-verified")
	expectedConfig := os.Getenv("EXPECTED_TINKERBELL_CONFIG_DIGEST")
	if !strings.HasPrefix(expectedConfig, "sha256:") || len(expectedConfig) != 71 {
		t.Fatal("candidate Docker config digest is required")
	}
	provider := framework.NewTinkerbell(t, framework.WithUbuntu137Tinkerbell())
	c := framework.NewClusterE2ETest(
		t, provider,
		framework.WithClusterSingleNode(v1alpha1.Kube137),
		framework.WithPhysicalSmokeCLI(),
		framework.WithControlPlaneHardware(1),
		framework.WithRegistryMirrorEndpointAndCert(constants.TinkerbellProviderName),
	).WithClusterConfig(
		api.ClusterToConfigFiller(api.WithLicenseToken(framework.GetLicenseToken())),
		func(cfg *cluster.Config) {
			cfg.TinkerbellDatacenter.Spec.IPXEBinary = bootFile
			cfg.Cluster.Spec.RegistryMirrorConfiguration.OCINamespaces = []v1alpha1.OCINamespace{{Registry: registry}}
		},
	)
	c.GenerateHardwareConfig()
	if len(c.TestHardware) != 1 {
		t.Fatal("expected exactly one reserved test machine")
	}
	var mac, nodeIP string
	for address, hw := range c.TestHardware {
		mac = address
		nodeIP = hw.IPAddress
	}
	// Capture bootstrap Smee before create removes its Docker container. Keep raw logs local.
	type evidence struct {
		offer, served, chain bool
		err                  error
	}
	observed := make(chan evidence, 1)
	go func() {
		var result evidence
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				result.err = ctx.Err()
				observed <- result
				return
			case <-ticker.C:
			}
			state, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}} {{.Image}}", "smee").Output()
			fields := strings.Fields(string(state))
			if err != nil || len(fields) != 2 || fields[0] != "true" {
				continue
			}
			if fields[1] != expectedConfig {
				result.err = fmt.Errorf("unexpected bootstrap Smee image config %s", fields[1])
				observed <- result
				return
			}
			break
		}
		cmd := exec.CommandContext(ctx, "docker", "logs", "--follow", "smee")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			result.err = err
			observed <- result
			return
		}
		cmd.Stderr = cmd.Stdout
		if err = cmd.Start(); err != nil {
			result.err = err
			observed <- result
			return
		}
		lines := bufio.NewScanner(stdout)
		lines.Buffer(make([]byte, 64*1024), 2*1024*1024)
		for lines.Scan() {
			var record struct {
				Msg, Message, Mac, IPAddress, BootFileName, Name, Filename, Base, Host, Route string
				FileSize, BytesSent, ContentSize                                              int64
			}
			if err := json.Unmarshal(lines.Bytes(), &record); err != nil {
				continue
			}
			message := strings.ToLower(record.Msg)
			if message == "" {
				message = strings.ToLower(record.Message)
			}
			if message == "sent dhcp response" && strings.EqualFold(record.Mac, mac) && record.IPAddress == nodeIP {
				if u, err := url.Parse(record.BootFileName); err == nil {
					switch path.Base(u.Path) {
					case bootFile:
						result.offer = true
					case "auto.ipxe":
						result.chain = true
					}
				}
			}
			if message == "file served" {
				if record.Host == nodeIP && record.Name == bootFile && record.FileSize > 0 {
					result.served = true
				}
				if record.Route == "embedded-ipxe" && record.Base == bootFile && record.ContentSize > 0 && record.BytesSent == record.ContentSize {
					result.served = true
				}
			}
			if result.offer && result.chain && result.served {
				break
			}
		}
		result.err = lines.Err()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		observed <- result
	}()
	defer func() {
		if _, err := os.Stat(c.KubeconfigFilePath()); err == nil {
			c.DeleteCluster()
		}
		c.ValidateHardwareDecommissioned()
		if !t.Failed() {
			writeSmokeStage(t, "passed")
		}
	}()
	writeSmokeStage(t, "create-started")
	c.CreateCluster(framework.WithControlPlaneWaitTimeout("20m"))
	writeSmokeStage(t, "created")
	select {
	case r := <-observed:
		if r.err != nil || !r.offer || !r.served || !r.chain {
			t.Fatalf("bootstrap Smee: target MAC received snponly DHCP offer=%t, served snponly=%t, log error=%v", r.offer, r.served, r.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no matching bootstrap Smee transfer recorded")
	}
	writeSmokeStage(t, "bootstrap-verified")
	c.ValidateCluster(v1alpha1.Kube137)
	kc := c.KubeconfigFilePath()
	nodes, err := c.KubectlClient.GetNodes(ctx, kc)
	if err != nil || len(nodes) != 1 {
		t.Fatal("expected one workload node")
	}
	var addressMatch, ready bool
	for _, a := range nodes[0].Status.Addresses {
		if a.Type == corev1.NodeInternalIP && a.Address == nodeIP {
			addressMatch = true
		}
	}
	for _, c := range nodes[0].Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if !addressMatch || !ready {
		t.Fatal("reserved hardware does not match the Ready node")
	}
	writeSmokeStage(t, "node-ready")
	deployment, err := c.KubectlClient.GetDeployment(ctx, "tinkerbell", constants.EksaSystemNamespace, kc)
	if err != nil {
		t.Fatal(err)
	}
	mapped := false
	for _, con := range deployment.Spec.Template.Spec.Containers {
		if con.Name == "tinkerbell" && con.Image == image {
			for _, env := range con.Env {
				if env.Name == "TINKERBELL_IPXE_OVERRIDE_ARCH_MAPPING" && env.Value == "7="+bootFile+",16="+bootFile {
					mapped = true
				}
			}
		}
	}
	if !mapped {
		t.Fatal("target Tinkerbell must run the mirrored candidate and use snponly for DHCP architectures 7 and 16")
	}
	pods, err := c.KubectlClient.GetPods(ctx, executables.WithKubeconfig(kc), executables.WithNamespace(constants.EksaSystemNamespace), executables.WithSelector("app=tinkerbell"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods {
		for _, con := range pod.Status.ContainerStatuses {
			if con.Name != "tinkerbell" || !con.Ready {
				continue
			}
			for _, digest := range allowed {
				if len(digest) == 71 && strings.HasSuffix(con.ImageID, digest) {
					writeSmokeStage(t, "helm-verified")
					return
				}
			}
		}
	}
	t.Fatal("no Ready Tinkerbell pod matched the candidate image digest")
}

func writeSmokeStage(t *testing.T, stage string) {
	t.Helper()
	if err := os.WriteFile(os.Getenv("SGX_TEST_STAGE"), []byte(stage+"\n"), 0600); err != nil {
		t.Fatal("could not record smoke verification stage")
	}
}
