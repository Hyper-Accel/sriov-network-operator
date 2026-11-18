# Bertha RNIC configuration-only mode

This profile is an offline rollout artifact. Do not apply it to the production
cluster until the infrastructure repair gate has been explicitly lifted.

## Responsibility boundary

`SriovOperatorConfig.spec.disableDevicePlugin: true` removes only the
operator-owned `sriov-device-plugin` DaemonSet. It preserves the config daemon,
node policies, node states, firmware/driver configuration and VF provisioning.
The default is false, preserving existing installations. Setting it back to false
allows the normal allocation DaemonSet to be reconciled again.

An identically named DaemonSet controlled by another object is not deleted.
Upgrade the SR-IOV operator in its existing mode first, or resolve ownership
explicitly; do not force-delete foreign resources to bypass this check.

This field is a new operator capability: the previously pinned upstream image
does not implement it. Build and verify the modified operator and CRD before
using the profile. `sriov-network-operator:dra-dev` is a local build tag, not a
published production release. Production values must use the verified image
digest from that build.

Disabling the DaemonSet does not terminate consumers, revoke their devices or
prove the kubelet has withdrawn legacy capacity. Release old consumers first,
then observe the old plugin Pods exiting and the old RNIC resource advertisement
reaching zero before enabling a DRA allocator over the same VFs.

## Generic hardware profile

Render with the existing Bertha values and the DRA override:

```sh
helm template sriov-network-operator deployment/sriov-network-operator-chart \
  --namespace sriov-network-operator \
  -f deployment/bertha/values.yaml \
  -f deployment/bertha/dra-values.yaml \
  --set-file 'extraDeploy[0]=deployment/bertha/dra-node-policy.yaml'
```

The result contains no hostname or PF PCI list. Approved nodes retain the
`hyperaccel.ai/thor2-planned=true` and `hyperaccel.ai/thor2-config=enabled`
eligibility labels. The policy matches Broadcom Thor2 PFs (`14e4:1760`) by
hardware identity and requests one RDMA-capable netdevice VF per PF, Ethernet
MTU 4200. A newly discovered matching PF on an approved node is handled by the
config daemon; the DRA networking driver discovers its usable VF after
provisioning. DRA itself does not enable firmware features or create VFs.

This is not an authorization to change arbitrary network cards. Verify eligible
nodes and PF purpose before applying hardware policy. Keep normal SR-IOV drain
coordination enabled; inspect any requested maintenance action on nodes running
control-plane, database or storage services.

## Existing-release migration

Do not blindly replace an existing Helm release's `extraDeploy` array. That can
delete its current policies or NADs. Inspect the installed release and policies
first. Where a single existing Thor2 policy is being generalized, set
`bertha.rnicPolicyName` to that existing name and retain its Helm ownership
instead of deleting and recreating it. Multiple existing policies require an
explicit overlap/convergence review before consolidation. A missing policy can
cause VF teardown even while the allocation plugin is disabled.

The DRA networking path uses DRANET and native ResourceClaims, not the legacy
`laas-rnic` NAD. Existing NADs may remain while old consumers are being retired;
their presence is not permission to request the old extended resource after
handoff.

## Runtime verification after repair

Before activation, verify VF RDMA is enabled in firmware, the expected VFs have
their own RDMA devices, the runtime NRI socket/configuration is available, and
no legacy consumer or allocator owns them. Then verify exclusive VF allocation,
net1/net2 naming, MTU, RDMA character-device isolation, release, restart and
cross-node traffic on real hardware. Offline schema/unit tests do not establish
those hardware or fabric properties.

Rollback reverses allocation ownership first: stop DRA consumers, complete their
release, stop the DRA networking allocator, then restore the legacy plugin.
Keep VF provisioning policies and existing unrelated network configuration.
