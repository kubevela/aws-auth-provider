# aws-auth-provider

A cluster credential provider for [cluster-gateway](https://github.com/oam-dev/cluster-gateway) that gives it access to Amazon EKS clusters. With it, a hub cluster reaches an EKS spoke without a kubeconfig or any other long-lived credential stored on the hub.

**Names.** The repository and the Go module are named `aws-auth-provider` (module path `github.com/kubevela/aws-auth-provider`). The things it installs keep the name `credential-provider-aws`: the binary, the image, the Helm chart, the ServiceAccount and the Lease. cluster-gateway knows the provider as `aws`.

It runs as a pod on the hub cluster. cluster-gateway calls it over gRPC with a cluster name and a per-spoke config. The provider assumes an IAM role in the spoke's account and returns:

- a short-lived EKS bearer token (`k8s-aws-v1.…`, a presigned `sts:GetCallerIdentity` URL, reported as valid for 14 minutes), and
- the cluster's API endpoint, CA certificate, version and health, from `eks:DescribeCluster`.

TLS serving, the caller check, validation of the config against the schema, caching, leader election, the registration Secret and health reporting come from the credential provider SDK in the cluster-gateway repository. This repository adds only the AWS calls.

## Per-spoke config

Each spoke cluster that uses this provider carries a JSON config. The provider publishes its schema in its registration Secret, and the SDK rejects configs that do not match.

| Field | Required | Meaning |
|---|---|---|
| `clusterName` | yes | The EKS cluster name in AWS. |
| `region` | yes | The AWS region of the cluster, for example `us-west-2`. Only lower-case letters, digits and `-` are accepted; anything else is refused as an invalid config before any call to AWS. |
| `roleArn` | yes | The spoke role to assume. It must have `eks:DescribeCluster` on the cluster and be mapped to a Kubernetes identity on the spoke. |
| `externalId` | yes | Sent unchanged as the external ID on every `sts:AssumeRole` call. It names the provider's ServiceAccount, see [External ID](#external-id). |
| `accountRoleArn` | no | A role to assume first, before `roleArn`. Use it when the spoke role trusts a role in its own account rather than the hub role. |
| `identity` | no | `podIdentity` or `irsa`: which hub identity starts the chain. Defaults to `defaultIdentity` from the settings file. |

Example:

```json
{
  "clusterName": "team-a-prod",
  "region": "us-west-2",
  "roleArn": "arn:aws:iam::222222222222:role/vela-team-a-prod",
  "externalId": "us-west-2/111111111111/hub1/vela-system/credential-provider-aws"
}
```

No other fields are allowed.

### External ID

The external ID names the provider's ServiceAccount on the hub cluster, in this format:

```
<region>/<hub account ID>/<hub cluster name>/<namespace>/<provider ServiceAccount>
```

For example, a provider running as the ServiceAccount `credential-provider-aws` in the namespace `vela-system` of the hub cluster `hub1` in account `111111111111`, region `us-west-2`:

```
us-west-2/111111111111/hub1/vela-system/credential-provider-aws
```

The provider sends the value unchanged; it does not check or build it. The trust policies of the account role and the spoke role enforce it with an `sts:ExternalId` condition, so a config that names another value is refused by AWS.

## Settings file

The provider reads a YAML settings file given with `--config-file`:

```yaml
allowedRoles:
  - arn:aws:iam::222222222222:role/vela-{cluster}
  - arn:aws:iam::333333333333:role/vela-shared
defaultIdentity: podIdentity
```

- `allowedRoles` (required, not empty): the roles a config may name in `roleArn` and `accountRoleArn`. A request whose roles are not on the list is refused before any call to AWS. An entry must match the role ARN exactly. `{cluster}` in an entry is replaced with the name cluster-gateway uses for the spoke, so one entry can cover one role per cluster. An entry with `{cluster}` never matches when that name contains anything other than letters, digits, `.`, `_` and `-`. Every entry must be a role ARN (`arn:aws…:iam::<12-digit account>:role/<name>`, with `{cluster}` allowed in it) without leading or trailing spaces; the provider does not start otherwise, and the error names the entry and its index.
- `defaultIdentity` (optional): `podIdentity` (the default) or `irsa`. The pod must have this identity, or the provider does not start, and its log names the missing identity and how to fix it.

Unknown keys are an error. The file is read once at start-up.

A request with an empty cluster name is refused as an invalid config, whatever the allowlist says.

## Hub identities

The provider gets its own AWS credentials from the pod environment. It does not use the AWS SDK's default credential chain, because that chain always prefers IRSA when both are present. Instead it builds one source per identity it finds:

| Identity | Enabled when these are set | Set by |
|---|---|---|
| `podIdentity` | `AWS_CONTAINER_CREDENTIALS_FULL_URI`; the token in `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` is sent with each request and re-read every time | The EKS Pod Identity agent, when a Pod Identity association exists for the ServiceAccount. |
| `irsa` | `AWS_WEB_IDENTITY_TOKEN_FILE`, `AWS_ROLE_ARN` and `AWS_REGION` | The chart, when `irsa.roleArn` is set: it mounts a projected `sts.amazonaws.com` token and sets `AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN`. It does not set `AWS_REGION`; with IRSA only (no Pod Identity association), set it in `extraEnv`. The EKS pod identity webhook would do it from the `eks.amazonaws.com/role-arn` annotation, but it skips a ServiceAccount that also has a Pod Identity association, so the pod would lose IRSA. |

If neither is present, the provider does not start. It also does not start when the IRSA variables are set without `AWS_REGION`. If both are present, a config can pick either with `identity`. The names of the identities the pod has are published in the registration Secret under the key `identities` (for example `podIdentity,irsa`).

Each identity's credentials are cached and refreshed one minute before they expire. Each request to the Pod Identity agent or to STS for the IRSA exchange times out after 10 seconds.

The SDK caches the spoke credentials and descriptions by the cluster name and the hash of the config bytes. The identity a config resolves to depends only on those bytes and on `defaultIdentity`, which the provider reads once at start. So two configs that resolve to different identities never share an entry, and a new `defaultIdentity` restarts the pods (the settings checksum is on the pod template) with empty caches.

The health check retrieves credentials from every identity the pod has. Every pod runs it every `healthCheckInterval`, and a pod whose check fails is not ready, so the Service stops sending calls to it. It uses the cached credentials, so a broken identity shows in readiness when the cached credentials are next refreshed, not at once.

Before each role chain the provider retrieves the hub credentials itself. If that fails, the request fails as temporary (`UNAVAILABLE`) with the text `hub identity <name>: <error>`, whatever the error is, even an `AccessDenied` from the hub's own token exchange. It is never reported as a refusal, so cluster-gateway keeps serving the cached credentials of the spokes on that identity instead of dropping them.

## IAM setup

The chain for one request is: hub role, then the optional account role, then the spoke role. The examples use a hub role `vela-credential-provider` in account `111111111111` and the external ID `us-west-2/111111111111/hub1/vela-system/credential-provider-aws`.

1. **Hub role.** Bound to the provider's ServiceAccount. For Pod Identity its trust policy trusts the service principal `pods.eks.amazonaws.com` (actions `sts:AssumeRole` and `sts:TagSession`) and you create a Pod Identity association. For IRSA it trusts the hub cluster's OIDC provider for that ServiceAccount (`sts:AssumeRoleWithWebIdentity`). One hub role may trust both, so the same role works for either identity. The hub role needs `sts:AssumeRole` on the role it assumes next. When it assumes the spoke role directly, it also needs `sts:TagSession` on the spoke role.
2. **Account role (optional).** Set `accountRoleArn` to go through a role in another account first. Its trust policy names the hub role and requires the external ID. With EKS Pod Identity, the session tags of the hub session are passed on to the roles assumed from it, so the account role's trust policy must allow `sts:TagSession` as well as `sts:AssumeRole` for the hub role. This is required with Pod Identity; it is still to be confirmed on the first run against real AWS. The account role needs `sts:AssumeRole` and `sts:TagSession` on the spoke role.
3. **Spoke role.** Its trust policy names the role that assumes it (the hub role, or the account role), requires the external ID (`sts:ExternalId`), allows `sts:TagSession`, and requires the session tag `vela-cluster` to equal the name cluster-gateway uses for the spoke. The provider sets that tag on every call. The role needs `eks:DescribeCluster` on its cluster, and the spoke cluster needs an EKS access entry (or an `aws-auth` mapping) that gives the role a Kubernetes identity and the permissions cluster-gateway needs.

Each assumed session lasts 900 seconds. The session name is `vela-<cluster>`.

Example trust policy for a spoke role in account `222222222222`, assumed directly by the hub role, for the spoke `team-a-prod`:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "AWS": "arn:aws:iam::111111111111:role/vela-credential-provider" },
      "Action": "sts:AssumeRole",
      "Condition": {
        "StringEquals": {
          "sts:ExternalId": "us-west-2/111111111111/hub1/vela-system/credential-provider-aws",
          "aws:RequestTag/vela-cluster": "team-a-prod"
        }
      }
    },
    {
      "Effect": "Allow",
      "Principal": { "AWS": "arn:aws:iam::111111111111:role/vela-credential-provider" },
      "Action": "sts:TagSession",
      "Condition": {
        "StringEquals": { "aws:RequestTag/vela-cluster": "team-a-prod" }
      }
    }
  ]
}
```

A spoke role can also be shared by several clusters of one account. Its trust policy then lists the allowed `vela-cluster` values. Isolation is weaker than with one role per spoke: any of the listed spokes' configs can use the role, so the provider's `allowedRoles` becomes the main control.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "AWS": "arn:aws:iam::111111111111:role/vela-credential-provider" },
      "Action": "sts:AssumeRole",
      "Condition": {
        "StringEquals": {
          "sts:ExternalId": "us-west-2/111111111111/hub1/vela-system/credential-provider-aws",
          "aws:RequestTag/vela-cluster": ["spoke-a", "spoke-b"]
        }
      }
    },
    {
      "Effect": "Allow",
      "Principal": { "AWS": "arn:aws:iam::111111111111:role/vela-credential-provider" },
      "Action": "sts:TagSession",
      "Condition": {
        "StringEquals": { "aws:RequestTag/vela-cluster": ["spoke-a", "spoke-b"] }
      }
    }
  ]
}
```

## Install with Helm

The chart is in `charts/credential-provider-aws`. The image it points at by default (`oamdev/credential-provider-aws`) is published by the release workflows below. Until the first release exists, build and push the image yourself and set `image.repository` and `image.tag` to it.

**Tested.** On 7 December 2026 the chart and the provider ran on two Amazon EKS 1.36 clusters, a hub and a spoke in one AWS account, with cluster-gateway and without KubeVela. EKS Pod Identity gave the provider its hub role, and the spoke mapped the spoke role through the `aws-auth` ConfigMap. A proxied read worked, a write was refused by RBAC, the token was renewed after about 11 minutes, and a wrong external ID, a wrong cluster name and a role outside `allowedRoles` were each refused.

**Not tested on a cluster yet:** IRSA as the hub identity, a spoke that uses EKS access entries, a hub and a spoke in different AWS accounts, an account role in the chain, and more than one replica.

### Prerequisites

- A hub EKS cluster on Kubernetes 1.24 or later, running cluster-gateway with credential provider support.
- Install the chart into `vela-system`, next to cluster-gateway. That is the namespace KubeVela's cluster-gateway reads its cluster Secrets from, and the chart must be installed in it. Only if the cluster-gateway pod runs in a different namespace, set `gateway.namespace`; see [The gateway's ServiceAccount](#the-gateways-serviceaccount).
- The name of the ServiceAccount cluster-gateway runs under. See [The gateway's ServiceAccount](#the-gateways-serviceaccount).
- The IAM roles from [IAM setup](#iam-setup).
- For EKS Pod Identity, the EKS Pod Identity Agent add-on on the hub cluster.
- Helm. The chart has been tested with Helm 4.1.4 only.

### Binding the identity

The chart creates the ServiceAccount `credential-provider-aws` in the install namespace. Bind the hub role to it in one of two ways:

- **EKS Pod Identity.** Create a Pod Identity association for the ServiceAccount `credential-provider-aws` in the install namespace, pointing at the hub role. The chart does not create it.
- **IRSA.** Set `irsa.roleArn` to the hub role. The chart adds the `eks.amazonaws.com/role-arn` annotation to the ServiceAccount. With IRSA only, also set `defaultIdentity: irsa`; see [Default identity](#default-identity).

Bind the identity before you install. EKS injects the identity's environment variables only when a pod is created, and the provider exits when it finds no identity. The crash loop that follows restarts the container, not the pod, so it never picks up an identity bound later. If you bound it after installing, restart the pods:

```
kubectl -n <namespace> rollout restart deployment/credential-provider-aws
```

A change to `irsa.roleArn` or `serviceAccount.annotations` through `helm upgrade` restarts the pods by itself: the ServiceAccount's checksum is on the pod template.

### A minimal values file

```yaml
gateway:
  secretNamespace: vela-system
  serviceAccount: kubevela-cluster-gateway
allowedRoles:
  - arn:aws:iam::222222222222:role/vela-{cluster}
```

For IRSA only, add the hub role, `defaultIdentity: irsa`, and `AWS_REGION` when the pod has no Pod Identity association:

```yaml
defaultIdentity: irsa
irsa:
  roleArn: arn:aws:iam::111111111111:role/vela-credential-provider
extraEnv:
  - name: AWS_REGION
    value: us-west-2
```

### Installing

```
helm install credential-provider-aws charts/credential-provider-aws -n vela-system -f values.yaml
```

The chart refuses to render, with a message naming the value, when `gateway.secretNamespace` is not the release namespace, `gateway.serviceAccount` is empty, `gateway.secretNamespace`, `gateway.serviceAccount` or a non-empty `gateway.namespace` is not a DNS-1123 label (lower-case letters, digits and `-`, at most 63 characters), a duration (`leaderElection.*`, `healthCheckInterval`) is not a string such as `15s`, `500ms` or `1m30s`, `allowedRoles` is empty or has an entry the provider would refuse at start-up (the same rules as in [Settings file](#settings-file)), `defaultIdentity` is not `podIdentity`, `irsa` or empty, a non-empty `irsa.roleArn` is not a role ARN, `commonLabels` sets a label the chart sets itself, or `replicas` is not a whole number of at least 1.

### Checking the install

```
kubectl -n vela-system get pods -l app.kubernetes.io/name=credential-provider-aws
kubectl -n vela-system get secret cluster-credential-provider-aws
```

Every ready pod serves calls. The leader is the pod that holds the Lease `credential-provider-aws` (`kubectl -n vela-system get lease credential-provider-aws`). It keeps the serving certificate in the Secret `credential-provider-aws-serving-cert`, and it writes the registration Secret `cluster-credential-provider-aws`, which tells cluster-gateway where the provider is and which config schema it accepts. The endpoint in it is the Service `credential-provider-aws.<namespace>.svc:8443`; see [Replicas](#replicas).

### Values

| Value | Default | Meaning |
|---|---|---|
| `image.repository` | `oamdev/credential-provider-aws` | Image repository. |
| `image.tag` | `""` | Image tag. Empty uses the chart's `appVersion` (`v0.1.0`), the tag the release pushes. |
| `image.pullPolicy` | `IfNotPresent` | When the kubelet pulls the image. |
| `imagePullSecrets` | `[]` | Secrets used to pull the image from a private registry. |
| `gateway.secretNamespace` | `vela-system` | Where cluster-gateway reads cluster Secrets. Must equal the release namespace. |
| `gateway.namespace` | `""` | The namespace cluster-gateway's pod and ServiceAccount run in. Empty means `gateway.secretNamespace`. Used for `--allowed-caller` and the network policy. |
| `gateway.serviceAccount` | `kubevela-cluster-gateway` | The name (not the `system:serviceaccount:...` username) of the ServiceAccount cluster-gateway runs under; the only caller the provider accepts. |
| `commonLabels` | `{}` | Extra labels added to every object the chart renders and to the pod template. They are never added to selectors. Values are rendered as strings. Keys the chart sets itself (`app.kubernetes.io/name`, `app.kubernetes.io/instance`, `app.kubernetes.io/version`, `app.kubernetes.io/managed-by`, `helm.sh/chart`) are refused. The Secret and Lease the provider creates at runtime do not get them. |
| `replicas` | `2` | Number of pods. See [Replicas](#replicas). |
| `leaderElection.leaseDuration` | `15s` | How long a Lease is valid before another pod may take it. |
| `leaderElection.renewDeadline` | `10s` | How long the leader keeps trying to renew before it gives the Lease up. |
| `leaderElection.retryPeriod` | `2s` | How often a pod tries to take or renew the Lease. |
| `allowedRoles` | `[]` | Required. The role ARNs a config may name; `{cluster}` is allowed. Written to the settings file. |
| `defaultIdentity` | `""` | `podIdentity`, `irsa` or empty. See [Default identity](#default-identity). |
| `irsa.roleArn` | `""` | Hub role for IRSA. Sets the `eks.amazonaws.com/role-arn` annotation on the ServiceAccount. |
| `serviceAccount.annotations` | `{}` | Extra annotations on the provider's ServiceAccount. |
| `tls.secretName` | `""` | A Secret with the keys `tls.crt`, `tls.key` and `ca.crt`, mounted at `/etc/credential-provider-aws-tls`. The certificate must be valid for the DNS name `credential-provider-aws.<namespace>.svc`, and `ca.crt` must be present and not empty: some issuers leave it empty, and the provider then fails at start. Every pod mounts it. Empty: the leader keeps a CA and a certificate in the Secret `credential-provider-aws-serving-cert`; see [Serving certificate](#serving-certificate). |
| `networkPolicy.enabled` | `true` | Render a NetworkPolicy for the pods. See [Network policy](#network-policy). |
| `networkPolicy.gatewayPodLabels` | `{}` | Labels of the cluster-gateway pods allowed to call the gRPC port. Empty allows any pod in the gateway namespace. |
| `podDisruptionBudget.enabled` | `true` | Render a PodDisruptionBudget with `minAvailable: 1` when `replicas` is above 1. See [Disruption budget](#disruption-budget). |
| `healthCheckInterval` | `30s` | How often every pod checks that its cloud identity works. A pod whose check fails is not ready. |
| `resources` | requests `cpu: 50m`, `memory: 64Mi`; no limits | Container resource requests and limits. |
| `nodeSelector` | `{}` | Node labels the pods must be scheduled on. |
| `tolerations` | `[]` | Tolerations for the pods. |
| `affinity` | `{}` | Affinity rules for the pods. |
| `podAnnotations` | `{}` | Extra annotations on the pods. |
| `extraEnv` | `[]` | Extra environment variables for the container. |
| `terminationGracePeriodSeconds` | `30` | Seconds a pod gets to stop and hand the Lease back. Keep it above `leaderElection.renewDeadline` plus 10 seconds (5 to drain, 5 to stop the servers). |

The provider name (`aws`), the ports (8443 for gRPC, 8081 for health), the settings file path and the resource names (`credential-provider-aws`) are fixed.

### Changing the allowlist

Edit `allowedRoles` and run `helm upgrade` with the same values file. The settings are in a ConfigMap whose checksum is on the pod template, so the pods restart and read the new list.

### Replicas

The chart runs two pods by default, behind the ClusterIP Service `credential-provider-aws`. cluster-gateway dials the Service, so each of its connections reaches one ready pod, and every pod answers calls. The pods elect a leader with the Lease `credential-provider-aws`. The leader writes the registration Secret and keeps the serving certificate; it serves calls like the others.

Readiness is the gRPC health service (`grpc.health.v1`) on the plaintext port 8081, with a native `grpc` probe. A pod reports `SERVING` while all three are true: its gRPC server accepts calls on port 8443, its serving certificate is loaded, and its last identity check passed. Otherwise it is not ready and the Service sends it no calls. The startup and liveness probes are TCP checks of port 8081, so an AWS outage makes the pods not ready but never restarts them.

Each pod keeps its own caches and calls AWS for the spokes it is asked about. With two pods, a spoke can cost up to twice the STS and EKS calls; the answers do not depend on which pod gives them.

When a pod stops, it reports `NOT_SERVING` at once, keeps answering for 5 seconds while the Service drops it, and then closes its connections. cluster-gateway then connects again through the Service and reaches another pod. When the leader stops, another pod takes the Lease within about one retry period (2 seconds) when the leader hands it back, or one lease duration (15 seconds) after a crash. A leader change does not change the registration, so cluster-gateway does not notice it.

If every pod is not ready (for example, the hub identity fails everywhere), the Service has no endpoint. cluster-gateway serves the credentials it has cached, and spokes with nothing cached fail.

With `replicas: 1`, a node failure takes longer. The pod is replaced only after the node is marked unreachable and the default 300-second toleration for `node.kubernetes.io/not-ready` and `node.kubernetes.io/unreachable` has run out: about 5 to 6 minutes in all. In that time cluster-gateway serves the credentials it has cached, and spokes with nothing cached fail. To shorten it, keep two replicas, or set shorter tolerations, so the pod is evicted sooner from a node that stops responding:

  ```yaml
  tolerations:
    - key: node.kubernetes.io/not-ready
      operator: Exists
      effect: NoExecute
      tolerationSeconds: 30
    - key: node.kubernetes.io/unreachable
      operator: Exists
      effect: NoExecute
      tolerationSeconds: 30
  ```

### Upgrades

The Deployment uses a rolling update with `maxSurge: 1` and `maxUnavailable: 0`: a new pod starts, becomes ready behind the Service, and only then an old pod stops. Calls in flight on the old pod finish; cluster-gateway then connects to a remaining pod.

Upgrading from a chart version that advertised the leader's pod IP (`--advertise-pod-ip`) changes the registration endpoint to the Service and the CA to the one in the new serving certificate Secret. cluster-gateway opens a new connection when it sees the new registration. During the rollout an old pod still holds the Lease and still advertises its own pod IP, so cluster-gateway keeps calling it. The first new pod fills the serving certificate Secret itself, becomes ready, and the rollout goes on. When the last old pod stops, a new pod takes the Lease and registers the Service and the new CA, and cluster-gateway opens a new connection. If an old pod takes the Lease in between, it advertises its pod IP until it stops. In the seconds between the old leader stopping and the new registration, cluster-gateway serves cached credentials. The upgrade also adds the Service, the serving certificate Secret and the PodDisruptionBudget.

### Disruption budget

The chart renders a PodDisruptionBudget with `minAvailable: 1` when `replicas` is above 1, so a node drain keeps one ready pod behind the Service. On Kubernetes 1.27 and later it sets `unhealthyPodEvictionPolicy: AlwaysAllow`, so a pod that is not ready (for example, during an identity outage) can always be evicted and a drain never hangs on it. Set `podDisruptionBudget.enabled: false` to render none.

### Serving certificate

Without `tls.secretName`, the chart creates the Secret `credential-provider-aws-serving-cert` empty, with `helm.sh/resource-policy: keep`. The first pod that starts fills it with a CA and a serving certificate for the Service names, the leader keeps it valid, and every pod loads the certificate from it and reloads it when it changes, without a restart. The registration Secret publishes the Secret's `ca.crt`, the CAs that cluster-gateway trusts.

The leader renews the serving certificate (valid 1 year) when two thirds of its life have passed, with the same CA. It replaces the CA (valid 10 years) in three steps 10 minutes apart: first the new CA is trusted, then it signs, then the old CA is dropped. cluster-gateway never meets a certificate that it does not trust. See the SDK's README for the details.

The Secret holds the CA key: anyone who can read it can issue a certificate that cluster-gateway trusts for this provider. Only the provider's ServiceAccount gets access to it from this chart. All pods share that ServiceAccount and each can become the leader, so each pod can read and update the Secret. Helm keeps the Secret on uninstall; delete it to start again with a new CA. If it is emptied, the leader starts again with a new CA, and the pods keep serving the certificate they loaded until the new one arrives.

With `tls.secretName` (for example, a cert-manager Certificate), the chart creates no such Secret; every pod mounts yours and reloads it when it changes.

### Default identity

The default identity is EKS Pod Identity. When `defaultIdentity` is empty, the chart writes `podIdentity` to the settings file, also when `irsa.roleArn` is set. IRSA is used only for a spoke whose config sets `identity: irsa`, or for every spoke without `identity` when you set `defaultIdentity: irsa`.

The provider does not start when its default identity is one the pod does not have. An install with IRSA only (`irsa.roleArn` set and no Pod Identity association) must set `defaultIdentity: irsa`. Otherwise the pods do not become ready, and the log says:

```text
defaultIdentity podIdentity is not available in this pod (available: irsa): an empty defaultIdentity means podIdentity; create an EKS Pod Identity association for the ServiceAccount, or set defaultIdentity to irsa
```

Set `defaultIdentity: irsa` also when you bind IRSA through `serviceAccount.annotations` instead of `irsa.roleArn`, or when the pod has both identities and you want IRSA as the default.

### The gateway's ServiceAccount

`gateway.serviceAccount` must be the ServiceAccount cluster-gateway really runs under. With a wrong name, every call from cluster-gateway fails the caller check. Find the name with:

```
kubectl -n <namespace> get deploy <gateway deployment> -o jsonpath='{.spec.template.spec.serviceAccountName}'
```

The provider accepts only `system:serviceaccount:<gateway.namespace>:<gateway.serviceAccount>`, and `gateway.namespace` defaults to `gateway.secretNamespace`. By default everything lives in `vela-system`: with KubeVela's vela-core chart, cluster-gateway runs as `kubevela-cluster-gateway` in `vela-system` and reads Secrets from `vela-system`, so leave `gateway.namespace` empty. Set `gateway.namespace` only when the gateway pod runs elsewhere. With the standalone cluster-gateway chart, it runs in its release namespace and reads Secrets from another one, `open-cluster-management-credentials` by default; install the provider in the Secrets namespace and set `gateway.namespace` to the gateway's release namespace:

```yaml
gateway:
  secretNamespace: open-cluster-management-credentials
  namespace: cluster-gateway
  serviceAccount: cluster-gateway
```

### Clusters that enforce owner-reference permissions

The registration Secret is owned by the provider's Deployment. Clusters that enforce owner-reference permissions (OpenShift, for example, or any cluster with the `OwnerReferencesPermissionEnforcement` admission plugin) require `delete` on an object to set its owner references. The chart does not grant `delete` on the registration Secret; on such clusters, add a Role and RoleBinding that grant `delete` on the Secret `cluster-credential-provider-aws` to the ServiceAccount `credential-provider-aws`.

### Network policy

With `networkPolicy.enabled: true` (the default), the pods accept traffic only on two ports: the gRPC port 8443 from pods in the gateway namespace (`gateway.namespace`, or the release namespace when that is empty), and the health port 8081 from anywhere, for the kubelet's probes. To allow only cluster-gateway on the gRPC port, set `networkPolicy.gatewayPodLabels` to labels that select its pods, for example:

```yaml
networkPolicy:
  gatewayPodLabels:
    app.kubernetes.io/name: cluster-gateway
```

Check the labels on your gateway pods; the example is not necessarily what your installation uses. The policy has no effect unless the cluster's network plugin enforces NetworkPolicies.

Treat the policy as a second line. The install namespace usually also holds other platform pods, so the real control is the caller check in the provider, which accepts only `gateway.serviceAccount`. Pods on the host network and traffic from the nodes usually bypass a NetworkPolicy. The health port is plaintext and open to anything, and serves only health.

### Kubernetes access

The chart grants the provider's ServiceAccount only what the provider uses. In the release namespace: `create` on Secrets, and `get` and `update` on the Secret `cluster-credential-provider-aws`; without `tls.secretName`, `get`, `list`, `watch` and `update` on the Secret `credential-provider-aws-serving-cert`; `get` on the Deployment `credential-provider-aws`; `create` on Leases, and `get` and `update` on the Lease `credential-provider-aws`. Cluster-wide: `create` on `tokenreviews`, to check callers. Kubernetes cannot limit `create` to a name, so a compromised provider could create new Secrets in the namespace, although it cannot read or change any other existing Secret.

### Uninstalling

```
helm uninstall credential-provider-aws -n vela-system
```

This removes everything the chart created, including the Deployment, except the Secret `credential-provider-aws-serving-cert`. Helm keeps that Secret because it holds the CA that cluster-gateway trusts. Delete it to start again with a new CA. Kubernetes then removes the registration Secret `cluster-credential-provider-aws`, because the Deployment owns it. The Lease `credential-provider-aws` is not owned by anything and stays until you delete it. The IAM roles and any Pod Identity association are not touched.

## Errors

Errors returned for AWS calls name the operation, the cluster and, when AWS sent one, the request ID, for example `sts:AssumeRole for cluster spoke-a: AccessDenied: ... (request ID 0c6b7f1e-...)`. The token presign names the EKS cluster instead (`sts:PresignGetCallerIdentity for EKS cluster ...`). They never contain keys, session tokens or bearer tokens.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--config-file` | none, required | Path of the settings file. |
| `--name` | `aws` | Provider name, a DNS label. cluster-gateway refers to the provider by this name. |
| `--allowed-caller` | none, required | The only username allowed to call, for example `system:serviceaccount:vela-system:kubevela-cluster-gateway`. |

`--namespace` and `--deployment-name` must have a value at start-up. `--namespace` defaults to the pod's namespace, read from the ServiceAccount's mounted `namespace` file. `--deployment-name` defaults to the `DEPLOYMENT_NAME` environment variable, so set that variable (or the flag) in the Deployment. Positional arguments are refused.

The flag `--advertise-pod-ip` of earlier versions is gone: the provider always advertises the Service. The remaining flags come from the SDK: `--namespace`, `--listen-address`, `--health-listen-address`, `--advertise-address`, `--deployment-name`, `--tls-cert-file`, `--tls-key-file`, `--tls-ca-file`, `--serving-cert-secret`, `--serving-cert-validity`, `--ca-validity`, `--shutdown-delay`, `--max-connection-age`, `--max-connection-age-grace`, `--leader-elect-lease-duration`, `--leader-elect-renew-deadline`, `--leader-elect-retry-period` and `--health-check-interval`. Run `credential-provider-aws --help` for the full list, and see the SDK's README for the ports, RBAC and deployment.

## Limits

- It has not yet been run against real AWS. The tests use fakes and a local HTTP server.
- There is a Helm chart, but it has not been installed on a real cluster. Its specs only render it with `helm template`.
- The image has not been built or published, so the chart's default `image.repository` does not exist yet.
- The CI and release workflows in `.github/workflows` have not run yet.
- AWS endpoint overrides from the environment (`AWS_ENDPOINT_URL`, `AWS_ENDPOINT_URL_*`, `AWS_CA_BUNDLE`) are not read. The provider's STS and EKS calls go to the regional endpoints of the config's `region`. The IRSA token exchange goes to the regional STS endpoint of `AWS_REGION` from the pod.
- The settings file, including the allowlist, is read only at start-up. Restart the pod after changing it.
- A cluster name used with a `{cluster}` allowlist entry may only contain letters, digits, `.`, `_` and `-`.

## How the SDK is imported

The provider imports the SDK as `github.com/oam-dev/cluster-gateway/credential-providers/sdk`. That module is not published under its module path yet. Until it is, `go.mod` replaces it with a commit on a fork:

```
replace github.com/oam-dev/cluster-gateway/credential-providers => github.com/guidewire-oss/cluster-gateway/credential-providers v0.0.0-20261204052232-7c850176ad03
```

The replacement is a normal module version, so `go build` and the Docker build fetch it from the network like any other dependency. Once the SDK is published upstream, the `replace` line can be removed.

## Build and test

Requires Go 1.27.

```
git clone https://github.com/guidewire-oss/aws-auth-provider.git
cd aws-auth-provider
```

```
make build   # bin/credential-provider-aws
make test        # all specs (Ginkgo), CGO_ENABLED=0, including the chart specs
make lint        # golangci-lint, go vet, gofmt and the license header check
make image       # docker build -t credential-provider-aws:dev .
make chart-lint  # helm lint on the chart
make chart-test  # only the chart specs
```

The chart specs run `helm template` and fail when `helm` is not on the PATH.

Workflows in `.github/workflows`:

| Workflow | When it runs | What it does |
|---|---|---|
| `go.yml` | PR to `main`, push to `main` | golangci-lint, gofmt, go vet, license header, `go mod tidy` diff; on PRs only, a multi-arch image build without push |
| `unit-test.yml` | same | Go specs, the chart specs included, with a coverage profile uploaded as an artifact |
| `chart-test.yml` | same | `make chart-lint` |
| `e2e-test.yml` | same | kind cluster, then `make e2e-image` and `make e2e` |
| `trivy-scan.yml` | PR to `main` | Builds the image, scans it with Trivy, uploads the SARIF; advisory, findings do not fail the PR |
| `commit-lint.yml` | PR to `main` | Checks the PR title starts with a conventional prefix such as `feat:`, `fix(chart):` or `feat!:` |
| `codeql-analysis.yml` | PR to `main`, push to `main`, weekly | CodeQL for Go |
| `registry.yml` | push to `main`, tags `v*` | Builds and pushes linux/amd64 and linux/arm64, generates an SBOM, signs the image and attests the SBOM with keyless cosign |
| `chart.yml` | tags `v*` | Checks the tag equals the chart's `appVersion`, packages the chart and pushes it to GHCR |
| `release.yml` | tags `v*` | Checks the tag equals the chart's `appVersion`, then creates the GitHub Release with generated notes and the chart package |

Images go to `ghcr.io/<owner>/oamdev/credential-provider-aws` and, when Docker Hub is configured, `docker.io/oamdev/credential-provider-aws`. The tag is `latest` for `main` and the git tag for `v*`. The chart goes to `oci://ghcr.io/<owner>/charts`.

Docker Hub publishing needs the repository secrets `DOCKER_USERNAME` and `DOCKER_PASSWORD`. Without both, the workflow pushes to GHCR only. Use a Docker Hub access token with Read & Write permission as the password.

The image is built from `golang:1.27.1` and runs on `gcr.io/distroless/static:nonroot` as the numeric user `65532:65532`, so `runAsNonRoot: true` works without `runAsUser`.

The specs include the SDK's conformance suite run against the provider. No spec calls AWS or any network beyond loopback.

### End-to-end tests

The suite in `test/e2e` installs the chart on the cluster of the current kubeconfig and talks to the provider over gRPC. It needs the build tag `e2e`, so `make test` does not run it.

It creates the namespace `credential-provider-aws-e2e` and a fake Pod Identity endpoint there: nginx serving fixed, fake AWS keys. It then checks that:

- both default replicas become ready, and the registration Secret has its six keys, the Service as its endpoint and the serving certificate Secret's `ca.crt` as its CA;
- one of the pods holds and renews the Lease;
- a call to each pod over TLS, checked against `ca.crt` from the registration and the Service name, with a token for the gateway's ServiceAccount, gets through to the AWS call;
- a call without a token, with a token of another ServiceAccount or with a token for another audience is refused;
- a config that breaks the schema, or names a role outside `allowedRoles`, is refused;
- a valid request fails at `sts:AssumeRole`, because AWS rejects the fake keys.

It cannot test the real AWS path. No spec gets a token from AWS or describes a real EKS cluster. That stays a manual test.

To run it locally with kind:

```
kind create cluster
make e2e-image
kind load docker-image credential-provider-aws:e2e
make e2e
```

`make e2e` needs `helm` on the PATH, and the cluster must be able to pull `nginx` from Docker Hub. When the cluster cannot reach AWS, the two specs that call STS wait up to two minutes each and still pass. Set `E2E_IMAGE` to test another image. The suite deletes its namespace at the end.

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE). Every Go source file carries the license header.
