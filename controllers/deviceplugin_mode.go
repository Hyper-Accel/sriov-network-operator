package controllers

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sriovnetworkv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
)

var errUnmanagedDevicePlugin = errors.New("device plugin is not controlled by this SriovOperatorConfig")

// ensureDevicePluginDisabled withdraws only the allocation process. Policies,
// node states, config daemons and their VF configuration remain authoritative.
func ensureDevicePluginDisabled(ctx context.Context, c client.Client, config *sriovnetworkv1.SriovOperatorConfig) error {
	key := types.NamespacedName{Namespace: config.Namespace, Name: "sriov-device-plugin"}
	var ds appsv1.DaemonSet
	if err := c.Get(ctx, key, &ds); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read device plugin before disabling: %w", err)
	}
	if !metav1.IsControlledBy(&ds, config) {
		return fmt.Errorf("%w: %s", errUnmanagedDevicePlugin, key)
	}
	if err := c.Delete(ctx, &ds, &client.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &ds.UID},
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("disable device plugin: %w", err)
	}
	return nil
}
