# Tier 1: suspend / resume (disk-only sleep)

Verifies the P0 requirement at the cheap tier: **sleep releases the pod's
CPU/memory; wake is a pod recreation measured in seconds**. Live process
memory is lost; everything on the late-bound Filestore workspace survives,
and so does the per-sandbox Service (stable DNS across the cycle). No GKE
Pod Snapshots involved — this works on any cluster. For memory-intact
hibernation, see [30-snapshot-hibernate.md](30-snapshot-hibernate.md).

The claim's `spec.operatingMode` is the dial: it declares intent (`Running` vs
`Suspended`). The controller copies it to the Sandbox, and overwrites a mode
set on the Sandbox directly. Observed state is reported by the Sandbox's
conditions: `Suspended=True`
(reason `PodTerminated`) once the pod is gone; `Ready` flips back to `True`
only when the recreated pod is Running with an IP.

## Suspend

Suspend and wake through the portal, not with a patch of the claim. The portal
unbinds the workspace before the pod goes away and binds it to the new pod. See
the teardown rules in the
[production hardening notes](../README.md#production-hardening-notes) for what
a suspend without the unbind does to the workspace.

Pick an employee and resolve their claim to its Sandbox (pod name = Sandbox
name). `GW` and `TOKEN` are the gateway address and the employee's token from
the [walkthrough](../README.md#4-provision-employees-and-measure):

```sh
EMP=alice
SB=$(kubectl -n openclaw-fleet get sandboxclaim "oc-$EMP" -o jsonpath='{.status.sandbox.name}')

curl -X POST "http://$GW/employees/$EMP/suspend" -H "Authorization: Bearer $TOKEN"
```

The call returns when the pod is gone.

What suspension actually is — **only the pod is gone**:

```sh
kubectl -n openclaw-fleet get pod "$SB"          # NotFound — resources released
kubectl -n openclaw-fleet get svc "$SB"          # per-sandbox Service survives
kubectl -n openclaw-fleet get sandbox "$SB" \
    -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}){"\n"}{end}'
# Suspended=True (PodTerminated), Ready=False (SandboxSuspended)
kubectl -n openclaw-fleet get sandboxclaim "oc-$EMP" -o jsonpath='{.status.podIPs}'
# empty — podIPs are cleared whenever the pod is absent
```

The workspace on Filestore survives, and the portal binds it to the new pod on
wake — plant a marker first if you want proof:

```sh
# before suspending:
kubectl -n openclaw-fleet exec "$SB" -- sh -c 'echo "remember me" > /workspace/.openclaw/marker.txt'
```

## Resume, and time the wake

Wake is a pod **recreation from the template** (the warm pool only serves
new claims — an existing Sandbox keeps its identity), so it costs one
scheduling + container-start cycle, not an image pull (the image is already
on the node in the steady state):

```sh
curl -X POST "http://$GW/employees/$EMP/wake" -H "Authorization: Bearer $TOKEN"
```

The call returns when OpenClaw answers, and reports the duration as `wake_ms`.
To see when the pod itself became ready, read the condition's timestamp:

```sh
kubectl -n openclaw-fleet get sandbox "$SB" \
    -o jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}'
```

Verify disk state survived the pod's death:

```sh
kubectl -n openclaw-fleet exec "$SB" -- cat /workspace/.openclaw/marker.txt   # -> remember me
```

## Notes

- **It is safe to call wake while suspension is still in progress** — the
  portal waits for the old pod to go before it asks for a new one. A platform
  that wakes on connect holds the user's first request during this window.
- The `Suspended` condition stays on the sandbox after a resume, with status
  `False` and reason `NotSuspended`; read its status, not its presence, and
  treat `Ready` as the signal that the sandbox can be used.
- If the Tier 2 snapshot policy ([10-policy.yaml](10-policy.yaml)) is
  installed and a Ready snapshot exists for this sandbox, the recreated pod
  will restore from it — that is Tier 2 behavior. To measure a pure Tier 1
  (cold-process) wake, run this before taking any snapshot of the sandbox,
  or delete its snapshots first.
