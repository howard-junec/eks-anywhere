//go:build e2e && (vsphere || all_providers)

package e2e

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/clientcmd"
	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	anywherev1 "github.com/aws/eks-anywhere/pkg/api/v1alpha1"
	"github.com/aws/eks-anywhere/pkg/clients/kubernetes"
	"github.com/aws/eks-anywhere/pkg/constants"
)

func newVSphereInPlaceWatchClient(kubeconfig string) (client.WithWatch, error) {
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := kubernetes.InitScheme(scheme); err != nil {
		return nil, err
	}
	return client.NewWithWatch(config, client.Options{Scheme: scheme})
}

type observedJoin struct {
	machineUID   types.UID
	bootstrapUID types.UID
}

type observedCPRollout struct {
	target    string
	completed bool
	deleted   bool
}

type vsphereInPlaceObservation struct {
	t       *testing.T
	client  client.WithWatch
	kcp     client.ObjectKey
	kcpUID  types.UID
	initial string
	joins   map[string]observedJoin
	// The released ControlPlaneUpgrade references Machines by name, without their UID.
	// Bind names to live Machine UIDs separately for each observed upgrade object.
	rollouts  map[types.UID]observedCPRollout
	members   map[types.UID]map[types.UID]bool
	lastState map[string]string
	gaps      int
	done      chan struct{}
	err       error
}

func (o *vsphereInPlaceObservation) Wait() error {
	<-o.done
	return o.err
}

func (o *vsphereInPlaceObservation) log(f string, args ...any) {
	o.t.Logf("%s %s", time.Now().UTC().Format(time.RFC3339Nano), fmt.Sprintf(f, args...))
}

func (o *vsphereInPlaceObservation) changed(key, message string) {
	if o.lastState[key] != message {
		o.log("%s %s", key, message)
		o.lastState[key] = message
	}
}

func (o *vsphereInPlaceObservation) list(ctx context.Context) (*anywherev1.ControlPlaneUpgradeList, error) {
	list := &anywherev1.ControlPlaneUpgradeList{}
	err := o.client.List(ctx, list, client.InNamespace(o.kcp.Namespace), client.MatchingFields{"metadata.name": o.kcp.Name + "-cp-upgrade"})
	return list, err
}

func (o *vsphereInPlaceObservation) watch(ctx context.Context, rv string) (watch.Interface, error) {
	return o.client.Watch(ctx, &anywherev1.ControlPlaneUpgradeList{}, client.InNamespace(o.kcp.Namespace), client.MatchingFields{"metadata.name": o.kcp.Name + "-cp-upgrade"}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: rv}})
}

func observeVSphereInPlaceRollouts(ctx context.Context, t *testing.T, c client.Client, clusterName string) (*vsphereInPlaceObservation, error) {
	t.Helper()
	wc, ok := c.(client.WithWatch)
	if !ok {
		return nil, fmt.Errorf("observer requires newVSphereInPlaceWatchClient")
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, fmt.Errorf("observer requires a bounded context")
	}
	o := &vsphereInPlaceObservation{t: t, client: wc, kcp: client.ObjectKey{Namespace: constants.EksaSystemNamespace, Name: clusterName}, joins: map[string]observedJoin{}, rollouts: map[types.UID]observedCPRollout{}, members: map[types.UID]map[types.UID]bool{}, lastState: map[string]string{}, done: make(chan struct{})}
	var kcp controlplanev1.KubeadmControlPlane
	if err := c.Get(ctx, o.kcp, &kcp); err != nil {
		return nil, err
	}
	o.kcpUID, o.initial = kcp.UID, kcp.Spec.Version
	if !strings.HasPrefix(o.initial, "v1.34.") || kcp.Spec.Rollout.Strategy.Type != controlplanev1.InPlaceUpgradeStrategyType {
		return nil, fmt.Errorf("unexpected baseline KCP %s version=%s rollout=%s", o.kcp, o.initial, kcp.Spec.Rollout.Strategy.Type)
	}
	o.log("observing stock v0.25.6; no bootstrap configuration is injected or manually edited")
	o.log("baseline KCP=%s uid=%s version=%s strategy=%s", o.kcp, o.kcpUID, o.initial, kcp.Spec.Rollout.Strategy.Type)
	if err := o.managerImages(ctx); err != nil {
		return nil, err
	}
	var machines clusterv1.MachineList
	if err := c.List(ctx, &machines, client.InNamespace(o.kcp.Namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName}); err != nil {
		return nil, err
	}
	initCount, workers := 0, 0
	for _, m := range machines.Items {
		var node corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: m.Status.NodeRef.Name}, &node); err != nil {
			return nil, err
		}
		o.log("baseline Machine=%s uid=%s specVersion=%s node=%s kubelet=%s", m.Name, m.UID, m.Spec.Version, node.Name, node.Status.NodeInfo.KubeletVersion)
		if _, cp := m.Labels[clusterv1.MachineControlPlaneLabel]; !cp {
			workers++
			continue
		}
		var cfg bootstrapv1.KubeadmConfig
		if err := c.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.Bootstrap.ConfigRef.Name}, &cfg); err != nil {
			return nil, err
		}
		initArgs := len(cfg.Spec.InitConfiguration.NodeRegistration.KubeletExtraArgs)
		joinArgs := len(cfg.Spec.JoinConfiguration.NodeRegistration.KubeletExtraArgs)
		marked := cfg.Spec.JoinConfiguration.ControlPlane != nil
		o.log("baseline Machine=%s bootstrap=%s bootstrapUID=%s initArgs=%d joinArgs=%d controlPlaneMarker=%t", m.Name, cfg.Name, cfg.UID, initArgs, joinArgs, marked)
		switch {
		case initArgs > 0 && joinArgs == 0 && !marked:
			initCount++
		case initArgs == 0 && joinArgs > 0 && marked:
			o.joins[m.Name] = observedJoin{machineUID: m.UID, bootstrapUID: cfg.UID}
		default:
			return nil, fmt.Errorf("unexpected bootstrap role for %s at baseline", m.Name)
		}
	}
	if initCount != 1 || len(o.joins) != 2 || workers != 1 {
		return nil, fmt.Errorf("unexpected baseline topology init=%d join=%d workers=%d", initCount, len(o.joins), workers)
	}
	list, err := o.list(ctx)
	if err != nil {
		return nil, err
	}
	if len(list.Items) != 0 {
		return nil, fmt.Errorf("previous ControlPlaneUpgrade already exists at baseline")
	}
	stream, err := o.watch(ctx, list.ResourceVersion)
	if err != nil {
		return nil, err
	}
	go func() { defer close(o.done); o.err = o.run(ctx, stream, list.ResourceVersion) }()
	return o, nil
}

func (o *vsphereInPlaceObservation) managerImages(ctx context.Context) error {
	for _, manager := range []struct{ ns, deployment, image string }{
		{constants.EksaSystemNamespace, constants.EksaControllerManagerDeployment, "public.ecr.aws/eks-anywhere/cluster-controller:v0.25.6-eks-a-130"},
		{constants.CapiKubeadmControlPlaneSystemNamespace, "capi-kubeadm-control-plane-controller-manager", "public.ecr.aws/eks-anywhere/kubernetes-sigs/cluster-api/kubeadm-control-plane-controller:v1.12.11-eks-a-130"},
		{constants.CapiKubeadmBootstrapSystemNamespace, "capi-kubeadm-bootstrap-controller-manager", "public.ecr.aws/eks-anywhere/kubernetes-sigs/cluster-api/kubeadm-bootstrap-controller:v1.12.11-eks-a-130"},
	} {
		var pods corev1.PodList
		if err := o.client.List(ctx, &pods, client.InNamespace(manager.ns)); err != nil {
			return err
		}
		found := false
		for _, pod := range pods.Items {
			if !pod.DeletionTimestamp.IsZero() || !strings.HasPrefix(pod.Name, manager.deployment+"-") {
				continue
			}
			for _, s := range pod.Status.ContainerStatuses {
				if s.Name != "manager" || !s.Ready {
					continue
				}
				for _, container := range pod.Spec.Containers {
					if container.Name != "manager" {
						continue
					}
					if container.Image != manager.image || s.ImageID == "" {
						return fmt.Errorf("unexpected manager on %s/%s: declared=%s imageID=%s expected=%s", pod.Namespace, pod.Name, container.Image, s.ImageID, manager.image)
					}
					o.changed("manager "+pod.Namespace+"/"+pod.Name, fmt.Sprintf("uid=%s specImage=%s imageID=%s", pod.UID, container.Image, s.ImageID))
					found = true
				}
			}
		}
		if !found {
			return fmt.Errorf("no ready manager pod in %s", manager.ns)
		}
	}
	return nil
}

func (o *vsphereInPlaceObservation) record(event string, cpu *anywherev1.ControlPlaneUpgrade) {
	ref := cpu.Spec.ControlPlane
	if ref.Name != o.kcp.Name || ref.Namespace != o.kcp.Namespace {
		return
	}
	// EKS-A records the KCP UID in an owner reference without controller=true.
	owns := false
	for _, owner := range cpu.OwnerReferences {
		if owner.UID == o.kcpUID && owner.Kind == "KubeadmControlPlane" && owner.Name == o.kcp.Name {
			owns = true
		}
	}
	if !owns {
		return
	}
	if !strings.HasPrefix(cpu.Spec.KubernetesVersion, "v1.35.") {
		return
	}
	if _, seen := o.rollouts[cpu.UID]; !seen {
		o.members[cpu.UID] = map[types.UID]bool{}
	}
	previous := o.rollouts[cpu.UID]
	o.rollouts[cpu.UID] = observedCPRollout{target: cpu.Spec.KubernetesVersion, completed: previous.completed || cpu.Status.Ready, deleted: previous.deleted || event == string(watch.Deleted)}
	o.changed("ControlPlaneUpgrade "+string(cpu.UID), fmt.Sprintf("event=%s resourceVersion=%s KCP=%s target=%s upgraded=%d remaining=%d ready=%t", event, cpu.ResourceVersion, o.kcp, cpu.Spec.KubernetesVersion, cpu.Status.Upgraded, cpu.Status.RequireUpgrade, cpu.Status.Ready))
}

// bindMembers resolves the name-only references while the particular CR still exists.
// A second GET prevents an old watch event for a deleted generation from acquiring
// membership evidence from a replacement CR with the same name (the ABA case).
func (o *vsphereInPlaceObservation) bindMembers(ctx context.Context) error {
	var current anywherev1.ControlPlaneUpgrade
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: o.kcp.Namespace, Name: o.kcp.Name + "-cp-upgrade"}, &current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, seen := o.rollouts[current.UID]; !seen {
		return nil
	}
	var resolved []types.UID
	for _, ref := range current.Spec.MachinesRequireUpgrade {
		original, join := o.joins[ref.Name]
		if !join || ref.Namespace != o.kcp.Namespace {
			continue
		}
		var m clusterv1.Machine
		if err := o.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &m); err != nil {
			return err
		}
		if original.machineUID != m.UID {
			continue
		}
		resolved = append(resolved, m.UID)
	}
	var verify anywherev1.ControlPlaneUpgrade
	if err := o.client.Get(ctx, client.ObjectKeyFromObject(&current), &verify); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if verify.UID != current.UID {
		return nil
	}
	for _, uid := range resolved {
		o.members[current.UID][uid] = true
	}
	return nil
}

func (o *vsphereInPlaceObservation) sample(ctx context.Context) (bool, error) {
	if len(o.rollouts) == 0 {
		return false, nil
	}
	if err := o.bindMembers(ctx); err != nil {
		return false, err
	}
	var kcp controlplanev1.KubeadmControlPlane
	if err := o.client.Get(ctx, o.kcp, &kcp); err != nil {
		return false, err
	}
	if kcp.UID != o.kcpUID || !strings.HasPrefix(kcp.Spec.Version, "v1.35.") {
		return false, nil
	}
	for name, original := range o.joins {
		uid := original.machineUID
		var m clusterv1.Machine
		if err := o.client.Get(ctx, client.ObjectKey{Namespace: o.kcp.Namespace, Name: name}, &m); err != nil {
			return false, err
		}
		if m.UID != uid {
			o.changed("replacement "+name, fmt.Sprintf("baselineUID=%s currentUID=%s", uid, m.UID))
			continue
		}
		var cfg bootstrapv1.KubeadmConfig
		if err := o.client.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.Bootstrap.ConfigRef.Name}, &cfg); err != nil {
			return false, err
		}
		if cfg.UID != original.bootstrapUID {
			o.changed("bootstrap replacement "+name, fmt.Sprintf("baselineUID=%s currentUID=%s", original.bootstrapUID, cfg.UID))
			continue
		}
		cond := meta.FindStatusCondition(m.Status.Conditions, clusterv1.MachineUpToDateCondition)
		configMismatch := cond != nil && cond.Status == metav1.ConditionFalse && strings.Contains(cond.Message, "KubeadmConfig is not up-to-date")
		// Limit diagnostics to booleans and counts. Condition messages can contain a diff of bootstrap data.
		initArgs := len(cfg.Spec.InitConfiguration.NodeRegistration.KubeletExtraArgs)
		joinArgs := len(cfg.Spec.JoinConfiguration.NodeRegistration.KubeletExtraArgs)
		marker := cfg.Spec.JoinConfiguration.ControlPlane != nil
		o.changed("Machine "+name, fmt.Sprintf("uid=%s version=%s target=%s bootstrap=%s initArgs=%d joinArgs=%d joinMarker=%t conditionNamesKubeadmConfig=%t", uid, m.Spec.Version, kcp.Spec.Version, cfg.Name, initArgs, joinArgs, marker, configMismatch))
		if !configMismatch || m.Spec.Version != kcp.Spec.Version || marker || joinArgs == 0 || initArgs != 0 {
			continue
		}
		var node corev1.Node
		if err := o.client.Get(ctx, client.ObjectKey{Name: m.Status.NodeRef.Name}, &node); err != nil {
			return false, err
		}
		patchVersion := strings.SplitN(kcp.Spec.Version, "-", 2)[0]
		if strings.SplitN(node.Status.NodeInfo.KubeletVersion, "-", 2)[0] != patchVersion {
			continue
		}
		var ids []string
		completedEarlier := false
		for id, rollout := range o.rollouts {
			if rollout.target == kcp.Spec.Version && o.members[id][uid] {
				completedEarlier = completedEarlier || (rollout.completed && rollout.deleted)
				ids = append(ids, string(id))
			}
		}
		if len(ids) < 2 || !completedEarlier {
			continue
		}
		sort.Strings(ids)
		if err := o.managerImages(ctx); err != nil {
			return false, err
		}
		o.log("CONFIRMED stock recurrent rollout KCP=%s kcpUID=%s target=%s baseline=%s ControlPlaneUpgradeUIDs=%s observedReadyThenDeleted=true Machine=%s machineUID=%s nodeKubelet=%s bootstrap=%s wasMarkedJoin=true joinMarker=false conditionNamesKubeadmConfig=true watchGaps=%d", o.kcp, o.kcpUID, kcp.Spec.Version, o.initial, strings.Join(ids, ","), name, uid, node.Status.NodeInfo.KubeletVersion, cfg.Name, o.gaps)
		return true, nil
	}
	return false, nil
}

func (o *vsphereInPlaceObservation) run(ctx context.Context, stream watch.Interface, rv string) error {
	defer func() {
		if stream != nil {
			stream.Stop()
		}
	}()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	check := func() bool {
		complete, err := o.sample(ctx)
		if err != nil {
			o.changed("sampling error", err.Error())
		}
		return complete
	}
	relist := false
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("recurring rollout inconclusive: observed %d ControlPlaneUpgrade UIDs, watch history gaps=%d: %w", len(o.rollouts), o.gaps, err)
		}
		if stream == nil {
			select {
			case <-ctx.Done():
				continue
			case <-ticker.C:
			}
			if relist {
				list, err := o.list(ctx)
				if err != nil {
					o.changed("relist error", err.Error())
					continue
				}
				for i := range list.Items {
					o.record("relist", &list.Items[i])
				}
				rv = list.ResourceVersion
				relist = false
			}
			var err error
			stream, err = o.watch(ctx, rv)
			if err != nil {
				if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
					o.gaps++
					relist = true
				}
				o.changed("watch start error", err.Error())
				continue
			}
			if check() {
				return nil
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
			if check() {
				return nil
			}
		case item, open := <-stream.ResultChan():
			if !open {
				stream.Stop()
				stream = nil
				continue
			}
			if item.Type == watch.Error {
				err := apierrors.FromObject(item.Object)
				if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
					o.gaps++
					relist = true
				}
				o.log("watch error at resourceVersion=%s: %v", rv, err)
				stream.Stop()
				stream = nil
				continue
			}
			if obj, err := meta.Accessor(item.Object); err == nil && obj.GetResourceVersion() != "" {
				rv = obj.GetResourceVersion()
			}
			if cpu, ok := item.Object.(*anywherev1.ControlPlaneUpgrade); ok {
				o.record(string(item.Type), cpu)
				if check() {
					return nil
				}
			}
		}
	}
}
