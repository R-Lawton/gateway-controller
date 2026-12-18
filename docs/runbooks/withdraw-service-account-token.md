# Stop old Pods after a ServiceAccount token withdrawal

> **Removing a declaration does not revoke credentials.** A stalled rollout
> can leave old Pods using and renewing tokens indefinitely. The controller
> removes the named projection from the desired template but does not force
> old Pods to terminate. Stopping those Pods does not promise immediate token
> invalidation: that also depends on the receiver's validation. Default token
> mounts and ServiceAccount permissions remain independent.

Use this procedure when the declaration has been removed from a Core Proxy
but old Pods must stop retaining its projection. It can interrupt all traffic
for that Proxy. It deletes the affected old ReplicaSets and their Pods, so
their rollback history is lost. It leaves the ServiceAccount and its bindings
in place.

You need Bash, `kubectl`, `jq` and administrator access to the affected
Deployment, ReplicaSets and Pods. Confirm your cluster context. Coordinate
with any GitOps, autoscaler or parent controller writers so the Proxy spec,
Deployment pause and replica count stay stable during the intervention. Keep
the declaration removed in the authoritative configuration as well.

For the configuration fields and a disposable example, see the
[file dependencies guide](../guides/file-dependencies.md#complete-controller-example).
Run the following blocks in the same Bash session. Substitute your namespace,
Proxy name and withdrawn declaration name in the first block.

## 1. Confirm withdrawal reached the owned Deployment

```bash
set -euo pipefail
NS=file-deps-example
PROXY=token-example
TOKEN=backend-auth
TOKEN_DIR="/var/run/praxis/service-account-tokens/$TOKEN"
PROXY_UID=$(kubectl -n "$NS" get proxy "$PROXY" -o jsonpath='{.metadata.uid}')
DEPLOYMENT_UID=$(kubectl -n "$NS" get deployment "$PROXY" -o jsonpath='{.metadata.uid}')

kubectl -n "$NS" get proxy "$PROXY" -o json | jq -e --arg token "$TOKEN" '
  .metadata.generation as $generation |
  ([.spec.serviceAccountTokens[]? | select(.name == $token)] | length) == 0 and
  any(.status.conditions[]?; .type == "TokenProjectionsApplied" and
      .status == "True" and .observedGeneration == $generation)'
```

Read the Proxy generation, replica count and conditions alongside the
Deployment ownership and template checks:

```bash
kubectl -n "$NS" get proxy "$PROXY" -o json |
  jq '{generation:.metadata.generation,servingReplicas:.status.servingReplicas,conditions:.status.conditions}'
kubectl -n "$NS" get deployment "$PROXY" -o json | jq -e \
  --arg proxy_uid "$PROXY_UID" --arg dir "$TOKEN_DIR" '
  any(.metadata.ownerReferences[]?; .controller == true and .uid == $proxy_uid) and
  all((.spec.template.spec.containers[]?, .spec.template.spec.initContainers[]?) |
      .volumeMounts[]?; .mountPath != $dir)'
```

Stop if these checks fail. Resolve withdrawal application before deleting old
workloads. Inspect `Ready`, `servingReplicas` and the Deployment's conditions:
`TokenProjectionsApplied=True` concerns the template; it does not mean old
Pods are gone. A current `Progressing=False/ProgressDeadlineExceeded` is
reported in the Proxy Ready message, with `RollingOut` or `NoReadyReplicas`.
The progress deadline does not terminate old Pods.

## 2. Identify all affected ReplicaSets and Pods

Select ReplicaSets by the Deployment owner UID and the withdrawn mount path,
including revisions currently scaled to zero. A Pod's controller owner is a
ReplicaSet, so use the ReplicaSet UIDs to locate its Pods.

```bash
owned_replicasets() {
  kubectl -n "$NS" get replicasets -o json | jq --arg uid "$DEPLOYMENT_UID" '
    [.items[] | select(any(.metadata.ownerReferences[]?;
       .controller == true and .uid == $uid))]'
}
OWNED_RS_UIDS=$(owned_replicasets | jq '[.[].metadata.uid]')
OLD_RS=$(owned_replicasets | jq --arg dir "$TOKEN_DIR" '
  [.[] | select(any((.spec.template.spec.containers[]?,
                     .spec.template.spec.initContainers[]?) | .volumeMounts[]?;
                    .mountPath == $dir))]')
printf '%s\n' "$OLD_RS" | jq '.[] | {name:.metadata.name,uid:.metadata.uid,replicas:.spec.replicas}'
kubectl -n "$NS" get pods -o json | jq --argjson uids "$OWNED_RS_UIDS" '
  .items[] | select(any(.metadata.ownerReferences[]?;
     .controller == true and (.uid as $uid | $uids | index($uid)) != null)) |
  {name:.metadata.name,uid:.metadata.uid,owners:.metadata.ownerReferences,
   deleting:.metadata.deletionTimestamp,mounts:[.spec.containers[]?.volumeMounts[]?]}'
```

Review these objects before continuing. This records live UIDs and all affected
revisions, including more than one old ReplicaSet. If there are no matching
ReplicaSets, inspect the Pod output for remaining or terminating Pods before
deciding whether intervention is still needed.

## 3. Pause and remove the affected revisions

Pausing alone does not stop ReplicaSets maintaining their Pod counts.
Kubernetes can still scale existing ReplicaSets while paused. Here the pause
prevents rollout to another template while the administrator deletes every
identified token-bearing revision. Praxis preserves `spec.paused` while
continuing to reconcile its desired template and replica count.

```bash
kubectl -n "$NS" patch deployment "$PROXY" --type=merge -p '{"spec":{"paused":true}}'
PAUSED_GENERATION=$(kubectl -n "$NS" get deployment "$PROXY" -o jsonpath='{.metadata.generation}')
kubectl -n "$NS" wait --for="jsonpath={.status.observedGeneration}=$PAUSED_GENERATION" \
  deployment/"$PROXY" --timeout=120s

while IFS=$'\t' read -r old_name old_uid; do
  kubectl -n "$NS" get replicaset "$old_name" -o json | jq -e \
    --arg uid "$old_uid" --arg owner "$DEPLOYMENT_UID" '
    .metadata.uid == $uid and any(.metadata.ownerReferences[]?;
      .controller == true and .uid == $owner)'
  kubectl -n "$NS" delete replicaset "$old_name" --cascade=foreground --wait=true --timeout=120s
done < <(printf '%s\n' "$OLD_RS" | jq -r '.[] | [.metadata.name,.metadata.uid] | @tsv')
```

Foreground deletion waits for dependent Pods to be removed. If it times out,
inspect the terminating Pods and their nodes before claiming access stopped.
Do not force-delete an unreachable Pod as proof its process has stopped.
An unexpected UID/owner change requires a fresh inspection.

Do not scale the Proxy to zero: its schema requires at least one replica.
Scaling the Deployment directly is also temporary because Praxis reconciles
its replica count. Deleting a Pod alone allows its ReplicaSet to recreate it.

## 4. Verify removal and recover without restoring the projection

This check examines every currently owned ReplicaSet and its Pods, plus Pods
owned by the originally recorded ReplicaSets. It therefore catches a recreated
ReplicaSet with a new UID and includes terminating Pods.

```bash
check_withdrawal() {
  local current_rs all_uids
  kubectl -n "$NS" get deployment "$PROXY" -o json | jq -e \
    --arg uid "$DEPLOYMENT_UID" --arg dir "$TOKEN_DIR" '
    .metadata.uid == $uid and
    all((.spec.template.spec.containers[]?, .spec.template.spec.initContainers[]?) |
        .volumeMounts[]?; .mountPath != $dir)'
  current_rs=$(owned_replicasets)
  printf '%s\n' "$current_rs" | jq -e --arg dir "$TOKEN_DIR" '
    all(.[]; all((.spec.template.spec.containers[]?,
                  .spec.template.spec.initContainers[]?) | .volumeMounts[]?;
                 .mountPath != $dir))'
  all_uids=$(printf '%s\n' "$current_rs" | jq --argjson old "$OWNED_RS_UIDS" \
    '([.[].metadata.uid] + $old) | unique')
  kubectl -n "$NS" get pods -o json | jq -e --argjson uids "$all_uids" --arg dir "$TOKEN_DIR" '
    all(.items[] | select(any(.metadata.ownerReferences[]?;
          .controller == true and (.uid as $uid | $uids | index($uid)) != null));
        all((.spec.containers[]?, .spec.initContainers[]?) | .volumeMounts[]?;
            .mountPath != $dir))'
}
for observation in 1 2 3 4 5; do
  check_withdrawal
  sleep 2
done
```

Every check must return `true` with exit code zero. Stop and investigate any
failure. Ten seconds is an observation window, not a guarantee against future
configuration changes. Keep the affected Deployment paused until the failed
startup setting or consumer configuration has been corrected in the Proxy.

For the disposable example, if the failure was an unavailable image, change
only that field. Keep `backend-auth` absent from `serviceAccountTokens`:

```bash
PINNED_IMAGE=ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
IMAGE_PATCH=$(jq -n --arg image "$PINNED_IMAGE" '{spec:{image:$image}}')
kubectl -n "$NS" patch proxy "$PROXY" --type=merge -p "$IMAGE_PATCH"
kubectl -n "$NS" get proxy "$PROXY" -o json | jq -e --arg token "$TOKEN" \
  'all(.spec.serviceAccountTokens[]?; .name != $token)'
kubectl -n "$NS" patch deployment "$PROXY" --type=merge -p '{"spec":{"paused":false}}'
kubectl -n "$NS" rollout status deployment/"$PROXY" --timeout=180s
kubectl -n "$NS" get proxy "$PROXY" -o yaml
for observation in 1 2 3 4 5; do
  check_withdrawal
  sleep 2
done
```

Confirm `Ready=True/DeploymentReady` and `TokenProjectionsApplied=True/Applied`
at the current Proxy generation. In the example, retained inline/Policy aliases
still report `ResolvedRefs=False/UnresolvedRefs` until their uses are removed;
the illustrative strings do not prevent startup. A real credential consumer
may require its configuration to be changed before readiness can recover.
Adding the declaration back would restore access and requires a separate
decision; it is not part of recovery from this withdrawal.

Keep the declaration absent and check for unexpected rollbacks or writers.
For the disposable example only, use the guide's namespace cleanup commands
after the observations complete. Do not delete a production namespace.

References: [Deployment pause and rollout behaviour](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/),
[paused Deployment scaling implementation](https://github.com/kubernetes/kubernetes/blob/v1.37.2/pkg/controller/deployment/sync.go),
[foreground garbage collection](https://kubernetes.io/docs/concepts/architecture/garbage-collection/#foreground-deletion)
and [ServiceAccount token validation](https://kubernetes.io/docs/reference/access-authn-authz/service-accounts-admin/).
