package controllers

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sriovnetworkv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/featuregate"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/render"
)

func devicePluginModeFixture(t *testing.T) (*runtime.Scheme, *sriovnetworkv1.SriovOperatorConfig, *appsv1.DaemonSet) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, sriovnetworkv1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	config := &sriovnetworkv1.SriovOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "mode-test", UID: "config-uid"},
		Spec:       sriovnetworkv1.SriovOperatorConfigSpec{DisableDevicePlugin: true},
	}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Name: "sriov-device-plugin", Namespace: config.Namespace, UID: "plugin-uid",
	}}
	if err := controllerutil.SetControllerReference(config, ds, scheme); err != nil {
		t.Fatal(err)
	}
	return scheme, config, ds
}

func TestDevicePluginDisabledPreservesProvisioning(t *testing.T) {
	// Given a managed allocation plugin alongside VF provisioning resources.
	scheme, config, plugin := devicePluginModeFixture(t)
	daemon := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Name: "sriov-network-config-daemon", Namespace: config.Namespace, UID: "daemon-uid",
	}}
	policy := &sriovnetworkv1.SriovNetworkNodePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "rdma", Namespace: config.Namespace},
		Spec:       sriovnetworkv1.SriovNetworkNodePolicySpec{NumVfs: 1, Mtu: 4200},
	}
	state := &sriovnetworkv1.SriovNetworkNodeState{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: config.Namespace},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, plugin, daemon, policy, state).Build()
	renderCalls := 0
	renderFn := func(string, *render.RenderData) ([]*unstructured.Unstructured, error) {
		renderCalls++
		return nil, nil
	}

	// When the allocation component reconciles in configuration-only mode.
	err := syncPluginDaemonObjs(context.Background(), c, scheme, config, featuregate.New(), renderFn, nil)

	// Then only the owned allocation DaemonSet is removed, without recreating it.
	if err != nil {
		t.Fatal(err)
	}
	if renderCalls != 0 {
		t.Fatalf("rendered allocation resources %d times while disabled", renderCalls)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(plugin), &appsv1.DaemonSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("allocation DaemonSet remains: %v", err)
	}
	var keptDaemon appsv1.DaemonSet
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(daemon), &keptDaemon); err != nil || keptDaemon.UID != daemon.UID {
		t.Fatalf("configuration daemon changed: uid=%s err=%v", keptDaemon.UID, err)
	}
	var keptPolicy sriovnetworkv1.SriovNetworkNodePolicy
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(policy), &keptPolicy); err != nil {
		t.Fatal(err)
	}
	if keptPolicy.Spec.NumVfs != 1 || keptPolicy.Spec.Mtu != 4200 {
		t.Fatalf("VF provisioning changed: %+v", keptPolicy.Spec)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(state), &sriovnetworkv1.SriovNetworkNodeState{}); err != nil {
		t.Fatalf("node state removed: %v", err)
	}
}

func TestDevicePluginDisabledRefusesForeignOwner(t *testing.T) {
	// Given an identically named plugin controlled by another configuration.
	scheme, config, plugin := devicePluginModeFixture(t)
	plugin.OwnerReferences[0].UID = types.UID("other-config")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, plugin).Build()

	// When this configuration tries to withdraw that plugin.
	err := ensureDevicePluginDisabled(context.Background(), c, config)

	// Then the ownership conflict is explicit and the foreign plugin survives.
	if !errors.Is(err, errUnmanagedDevicePlugin) {
		t.Fatalf("expected ownership error, got %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(plugin), &appsv1.DaemonSet{}); err != nil {
		t.Fatalf("foreign plugin was removed: %v", err)
	}
}

func TestDevicePluginDisabledWithoutExistingPlugin(t *testing.T) {
	// Given a configuration-only installation with no allocation DaemonSet.
	scheme, config, _ := devicePluginModeFixture(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build()

	// When the disabled component reconciles again.
	err := ensureDevicePluginDisabled(context.Background(), c, config)

	// Then absence is already converged.
	if err != nil {
		t.Fatal(err)
	}
}

func TestDevicePluginDefaultRecreatesAllocation(t *testing.T) {
	// Given configuration-only mode has ended and no allocation plugin exists.
	scheme, config, plugin := devicePluginModeFixture(t)
	config.Spec.DisableDevicePlugin = false
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build()
	desired := plugin.DeepCopy()
	desired.UID = ""
	desired.OwnerReferences = nil
	gvk, err := apiutil.GVKForObject(desired, scheme)
	if err != nil {
		t.Fatal(err)
	}
	desired.SetGroupVersionKind(gvk)
	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		t.Fatal(err)
	}
	renderFn := func(string, *render.RenderData) ([]*unstructured.Unstructured, error) {
		return []*unstructured.Unstructured{{Object: data}}, nil
	}

	// When normal allocation reconciliation resumes.
	err = syncPluginDaemonObjs(context.Background(), c, scheme, config, featuregate.New(), renderFn, nil)

	// Then the normal managed DaemonSet is created again.
	if err != nil {
		t.Fatal(err)
	}
	var restored appsv1.DaemonSet
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(plugin), &restored); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(&restored, config) {
		t.Fatal("restored plugin is not controlled by the configuration")
	}
}
