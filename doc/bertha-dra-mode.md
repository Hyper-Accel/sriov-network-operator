# Bertha RNIC DRA mode

The installed Bertha release uses this profile. The operator provisions Thor2
VFs; DRANET and native ResourceClaims allocate them. The legacy
`hyperaccel.ai/bertha_rnic` device plugin is not deployed.

## Responsibility boundary

`SriovOperatorConfig.spec.disableDevicePlugin: true` removes only the
operator-owned `sriov-device-plugin` DaemonSet. Config daemon, node policies,
node states and VF provisioning stay. The default is false. An identically
named DaemonSet owned by another object is not deleted. The field is not in the
upstream image; `images.operator` in `dra-values.yaml` is the image built from
this branch. The workflow that builds and publishes it is not in this
repository yet.

`featureGates.blockDevicePluginUntilConfigured: false` stops the config daemon
from waiting (up to two minutes per wait) for a device plugin Pod that never
starts. Measured effect on 105: `____`.

## Drain

`disableDrain` stays `true`. Without a reboot, operator drain evicts only Pods
that request `hyperaccel.ai/*` extended resources. Pods that hold a DRANET
(`dra.net`) ResourceClaim would keep running while their VF is recreated. Upstream
#1151 adds DRA-aware drain, but it matches only claims allocated by the
`sriovnetwork.k8snetworkplumbingwg.io` driver, so importing it alone is not
enough to turn drain on here. Until drain handles `dra.net`, the RNIC usage
check below is the only protection for VF consumers.

## Render and upgrade

```sh
P=deployment/bertha
ARGS=(
  -f "$P/values.yaml" -f "$P/dra-values.yaml"
  --set-file "extraDeploy[0]=$P/dra-node-policy.yaml"
  --set-file "extraDeploy[1]=$P/pool-config.yaml"
  --set-file "extraDeploy[2]=$P/dra-network.yaml"
  --set-file "extraDeploy[3]=$P/dra-vf-policies.yaml"
)
helm template sriov-network-operator deployment/sriov-network-operator-chart \
  -n sriov-network-operator "${ARGS[@]}"
```

Before `helm upgrade` or `helm rollback`, compare the whole release, manifest
and hooks, object by object. Any change other than the intended one is a stop.

Run in Bash and get `CUR` again before every step. Each side is saved to a
file; any `STOP` line means the comparison is not valid.

```bash
set -o pipefail
H=(helm -n sriov-network-operator)
rel()  { "${H[@]}" get manifest sriov-network-operator --revision "$1" &&
         "${H[@]}" get hooks sriov-network-operator --revision "$1"; }
norm() { yq ea -o=json -I=0 '[select(.kind)] | sort_by(.kind, .metadata.name) | .[] | sort_keys(..)'; }
CUR=$("${H[@]}" history sriov-network-operator --max 1 -o json | jq -e '.[0].revision') || echo STOP
rel "$CUR" | norm > cur.json || echo STOP
helm template sriov-network-operator deployment/sriov-network-operator-chart \
  -n sriov-network-operator "${ARGS[@]}" | norm > new.json || echo STOP
diff cur.json new.json
```

The private operator image gets `operator.imagePullSecrets`. Do not use the
global `imagePullSecrets`: it is passed to every operator-managed DaemonSet
and restarts their Pods.

## VF policies

| Policy | Nodes | Priority | VFs per PF |
| --- | --- | --- | --- |
| `thor2-bertha-xlarge-101` (`dra-node-policy.yaml`) | all labeled RNIC nodes | 10 | 1 |
| `thor2-<node>-<n>vf` (`dra-vf-policies.yaml`) | one node each, from `bertha.vfsPerPort` | 5 | n |

101, 102 and 105 have two VFs per PF (four `bertha-rnic` devices per node).
VFs of one PF share its `pcieRoot`; the portal uses that attribute to put a
two-VF request on different ports.

Change the count with per-node entries, one node per upgrade. Do not change
`numVfs` in the shared policy: every node's SriovNetworkNodeState changes at
once. A new installation with all entries reaches the same node-state spec.

## Changing one node

```sh
NS=sriov-network-operator NODE=bertha-xlarge-101
POD=$(kubectl -n $NS get pod -l app=sriov-network-config-daemon \
  --field-selector spec.nodeName=$NODE -o name)
```

1. Stop new RNIC allocations to the node, then confirm RNIC usage is zero:
   no allocated `dra.net` claim on the node and no host process holding an
   RDMA device.

   ```sh
   kubectl get resourceclaims -A -o json | jq --arg n $NODE '[.items[] |
     select(any(.status.allocation.devices.results[]?;
       .driver == "dra.net" and .pool == $n))] | length'          # 0
   kubectl -n $NS exec $POD -- chroot /host sh -c \
     'ls -l /proc/[0-9]*/fd 2>/dev/null | grep -c /dev/infiniband/; rdma res show'
   # 0 fd holders; no "ctx" count above 0
   ```

2. Arm the reboot guard below, then run `helm upgrade` immediately.
3. Expect only this node's node-state generation to increase, by one. The
   daemon writes `sriov_numvfs` 0 then n: every VF on the node is recreated,
   the PF closes and reopens (carrier count +2; PF IP kept), and new VFs stay
   admin down on the host until DRANET moves them into a Pod.
4. Wait for `syncStatus: Succeeded`, 2n devices in the node's ResourceSlice and
   `rebootCount: 0` in the tracker file (the daemon resets it), then reopen
   allocations.

## Reboot guard

If writing `sriov_numvfs` fails with ENOMEM, the generic plugin requests the
`pci=realloc` kernel argument. On these Ubuntu hosts the daemon cannot add it,
so it reboots the node at once (no drain while `disableDrain: true`), up to
five times per generation.

The daemon does not reboot when `/var/lib/sriov/reboot-tracker.yaml` holds the
node state's current generation and `rebootCount` is 5 or more
(`MaxRebootsPerGeneration`); it reports `RebootLimitReached` and sync
`Failed` instead. The tracker is read only on that path and written only
before a reboot and after a successful apply. This was checked for config-daemon
`sha256:d3517f9c…` (source `9163bcc7`) by source, disassembly and a unit test
of its tracker package. It has not been exercised by a real ENOMEM.

```sh
F=/var/lib/sriov/reboot-tracker.yaml
GEN=$(kubectl -n $NS get sriovnetworknodestate $NODE -o jsonpath='{.metadata.generation}')
kubectl -n $NS exec $POD -- chroot /host cat $F   # save the original
kubectl -n $NS exec $POD -- chroot /host sh -c \
  "printf 'generation: %s\nrebootCount: 5\n' $((GEN + 1)) > $F.new && mv $F.new $F"
kubectl -n $NS exec $POD -- chroot /host cat $F   # generation: GEN+1, rebootCount: 5
kubectl -n $NS get sriovnetworknodestate $NODE -o jsonpath='{.metadata.generation}'  # still $GEN
```

Run the upgrade only if both re-reads match. Afterwards the generation must be
exactly `GEN+1`.

Stop on a failed write, a re-read that does not match, an unexpected
generation, an apply whose outcome is unclear, ENOMEM in the daemon log or
sync `Failed`. Keep new RNIC allocations blocked and make no further change:
no tracker write or restore, no upgrade or rollback, no next node.

The tracker protects only the generation it names, and the daemon may still be
applying an older generation than the API shows. If the generation has moved
past the guarded one, the existing file no longer protects the new generation,
and rewriting it for the newest one can remove the guard from the generation
the daemon is still applying. Do not touch the tracker until you have
established whether the older apply has finished, whether a retry or an
in-memory reboot request is pending, whether a reboot has started, and which
generation the daemon is actually applying; then decide on a recovery.

Restore the original file only if the generation is still `GEN`, sync is
`Succeeded` and no apply or reboot request is in progress. After a successful
apply nothing needs restoring: the daemon writes `rebootCount: 0` itself.

After an ENOMEM the request for `pci=realloc` stays in the daemon's memory, so
every later apply, including a rollback, takes the reboot path and fails while
the guard is armed. Restarting that node's config-daemon Pod may be needed.

## Rollback

Use the same preconditions as a change: allocations blocked, RNIC usage zero,
guard armed for the next generation. Start only from a settled node: sync
`Succeeded` at the current generation and no ENOMEM. After `Failed`, ENOMEM or
an unexpected generation, arming the guard for the next generation and rolling
back hits the same race; follow the stop rule above instead. Going from 2 to 1
VF recreates every VF on the node. Return one node at a time and compare again
before each step.

`helm rollback` restores the whole release. Rolling back to the revision
before a node's change also removes every policy added later, and those
nodes go back to one VF with all their VFs recreated. Roll back only if the
current and target revisions differ by that node's `thor2-<node>-2vf`
policy alone:

```bash
rel "$TARGET" | norm > target.json || echo STOP
diff cur.json target.json   # only that one policy
```

Otherwise remove just that node from the current values and upgrade. The
render must differ from the current release by that one policy; other nodes'
node states do not change.

```bash
ARGS+=(--set "bertha.vfsPerPort.$NODE=null")
helm template sriov-network-operator deployment/sriov-network-operator-chart \
  -n sriov-network-operator "${ARGS[@]}" | norm > new.json || echo STOP
diff cur.json new.json   # only that node's policy removed
helm upgrade sriov-network-operator deployment/sriov-network-operator-chart \
  -n sriov-network-operator "${ARGS[@]}"
```

Then remove the entry from `dra-values.yaml` in the repository.

While any node has two VFs per PF, do not roll the portal back to a version
that ignores `laas/rnic-distinct-attribute`; it can put both VFs of a two-VF
request on one port. Return those nodes to one VF first, then the portal.
