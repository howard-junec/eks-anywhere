//go:build e2e && (vsphere || all_providers)

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/eks-anywhere/internal/pkg/api"
	"github.com/aws/eks-anywhere/pkg/api/v1alpha1"
	"github.com/aws/eks-anywhere/pkg/features"
	"github.com/aws/eks-anywhere/test/framework"
)

func TestVSphereKubernetes134To135StockInPlaceUpgradeLoop_3CP_1Worker(t *testing.T) {
	t.Setenv(features.VSphereInPlaceEnvVar, "true")
	// Use the same packaged CLI for the framework and the independently observed upgrade.
	binary, err := framework.DefaultLocalEKSABinaryPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if plugin, err := exec.LookPath("eksctl-anywhere"); err != nil || plugin != binary {
		t.Fatalf("expected the test CLI at %s, resolved %q (err=%v)", binary, plugin, err)
	}
	if out, err := exec.Command("eksctl", "anywhere", "version").CombinedOutput(); err != nil {
		t.Fatalf("could not run the packaged CLI through eksctl: %v\n%s", err, out)
	}
	provider := framework.NewVSphere(t, framework.WithUbuntu2204134())
	test := framework.NewClusterE2ETest(t, provider).WithClusterConfig(
		api.ClusterToConfigFiller(api.WithControlPlaneCount(3), api.WithWorkerNodeCount(1),
			api.WithStackedEtcdTopology(), api.WithInPlaceUpgradeStrategy(),
			api.WithLicenseToken(framework.GetLicenseToken())),
		api.VSphereToConfigFiller(api.RemoveEtcdVsphereMachineConfig()),
		provider.WithKubeVersionAndOS(v1alpha1.Kube134, framework.Ubuntu2204, nil),
	)
	test.CreateCluster()
	t.Cleanup(func() { test.DeleteCluster() })
	test.GenerateSupportBundleOnCleanupIfTestFailed()
	test.ValidateClusterState()
	test.StopIfFailed()

	watchClient, err := newVSphereInPlaceWatchClient(test.KubeconfigFilePath())
	if err != nil {
		t.Fatal(err)
	}
	test.UpdateClusterConfig(api.ClusterToConfigFiller(api.WithKubernetesVersion(v1alpha1.Kube135)),
		api.VSphereToConfigFiller(provider.Ubuntu135Template()))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	obs, err := observeVSphereInPlaceRollouts(ctx, t, watchClient, test.ClusterName)
	if err != nil {
		t.Fatalf("could not start upgrade observation: %v", err)
	}
	defer func() { cancel(); _ = obs.Wait() }()

	// Use the same release binary and arguments as the framework. The controller
	// can keep reconciling after the CLI returns, so observe it independently.
	args := []string{"anywhere", "upgrade", "cluster", "-f", test.ClusterConfigLocation, "-v", "6"}
	if os.Getenv(framework.BundlesOverrideVar) == "true" {
		args = append(args, "--bundles-override", "bin/local-bundle-release.yaml")
	}
	cmd := exec.CommandContext(ctx, "eksctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatalf("could not start the upgrade CLI: %v", err)
	}
	cliDone := make(chan error, 1)
	go func() { cliDone <- cmd.Wait() }()
	select {
	case cliErr := <-cliDone:
		t.Logf("upgrade CLI exited (err=%v); checking the controller observation", cliErr)
	case <-obs.done:
		cancel()
		t.Logf("observation finished while CLI was running; CLI exited with %v", <-cliDone)
	}
	if err := obs.Wait(); err != nil {
		t.Fatalf("did not confirm a repeated in-place control plane upgrade: %v", err)
	}
}
