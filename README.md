# Infisical Provider for Secrets Store CSI Driver

Infisical provider for the [Secrets Store CSI driver](https://github.com/kubernetes-sigs/secrets-store-csi-driver) will allow you to mount Infisical secrets directly into your Kubernetes pods while maintaining secret-zero in your Kubernetes cluster.

## Installation

### Prerequisites

* Kubernetes version >= 1.20
* [Secrets store CSI driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/installation.html) installed with `tokenRequests` audience configured
* Kubernetes service account configured for [native authentication](https://infisical.com/docs/documentation/platform/identities/kubernetes-auth) with Infisical

### Using helm (Recommended)
```bash
helm repo add infisical-helm-charts 'https://dl.cloudsmith.io/public/infisical/helm-charts/helm/charts' 
  
helm repo update

helm install infisical-csi-provider infisical-helm-charts/infisical-csi-provider
```

### Using yaml

You can also install using the deployment config in the `deployment` folder:

```bash
kubectl apply -f deployment/infisical-csi-provider.deployment.yaml
```

## Usage
For guidance, refer to the official documentation [here](https://infisical.com/docs/integrations/platforms/kubernetes-csi).

## Mounting every key under a path

An entry of `secrets` that leaves out `secretKey` is a folder entry: it mounts every key under
`secretPath`, each as a file named after the key. `secretKeyPrefix` restricts it to the keys starting
with that prefix. Folder and named entries mix freely, and every distinct path is listed once per mount.

```yaml
  parameters:
    secrets: |
      - fileName: "db-password"      # one named key, as before
        secretPath: "/"
        secretKey: "DB_PASSWORD"
      - secretPath: "/cdn"           # every key under /cdn
      - secretPath: "/overrides"     # only the keys under /overrides that start with CDN_
        secretKeyPrefix: "CDN_"
```

- A folder entry takes no `fileName`, and `secretKeyPrefix` is rejected on an entry with a `secretKey`.
- Two entries that would write the same file fail the mount with an error naming both secrets, rather
  than one value silently winning. That includes a key appearing under two folder entries.
- The file name `.infisical-read-window-closed` is reserved, see below.

## Bounding how long secrets stay readable

By default a mounted secret stays readable for the pod's whole life, which hands the same access to
anything that later achieves code execution inside it. Setting `windowDuration` serves the secrets
only while the containers are freshly started, which is when the application actually needs them.

```yaml
  parameters:
    windowDuration: "5m"
```

Once the window closes, the provider serves empty files and stops calling Infisical altogether: the
secret never leaves the platform, rather than being fetched and then withheld. The driver writes back
whatever payload the provider returns, which is what blanks the file. When a container restarts, the
window reopens, because a restarted container gets a fresh start time and needs its secrets again,
and the kubelet replays nothing on its behalf.

Folder entries cannot be expanded without calling Infisical, so while the window is closed their files
are not served at all. The response carries a single empty `.infisical-read-window-closed` file
instead, alongside the empty files of any named entries: the driver writes nothing for a response with
no files, which would leave the old ones readable, and with the marker it removes every file the
response does not name. Applications reading the mount should ignore that file.

The window is evaluated from the pod's own status in the API server, which the pod cannot forge, so the
provider needs to read pods. Set `readWindow.enabled=true` on the chart to grant that and to scope the
watch to each node; the permission is not granted otherwise, since most installs will not use this.

Things this needs to work, and things it does not do:

- **Rotation must be enabled on the driver**, with `--enable-secret-rotation=true` and a short
  `--rotation-poll-interval`. The provider is otherwise only called at mount time and nothing ever
  closes. The file blanks up to one poll interval after the window ends, and refills up to one
  interval after a restart, so applications should retry their first read.
- **It is incompatible with `secretObjects`.** The driver syncs mounted contents into a
  namespace-scoped Kubernetes Secret independently of the window, so closing one pod's window writes
  empty values into a Secret that other workloads may read. A per-pod exposure window cannot be
  expressed through a cluster-wide object, and the provider cannot detect the conflict itself:
  `spec.secretObjects` is not part of `spec.parameters`, which is all it receives.
- **The window must be comfortably longer than it takes a grant to become usable.** Against a
  self-hosted instance, permission changes took about 11 seconds to take effect, which is why one
  minute is too tight and five is the suggested starting point.
- **A volume is the unit of enforcement, a container is the unit of decision.** There is one file for
  every container mounting the volume, so if two of them mount it, either one restarting refills the
  file for both, and a long-running container regains access when its neighbour crashes. A tight window
  wants exactly one consumer per volume.
- Nothing protects the secret *during* the window. Code running in the pod while it is open reads
  the file. What this removes is the standing ability to read it for hours or days afterwards.

Leaving `windowDuration` unset keeps the previous behaviour.

## Reloading changed secrets

A closed window normally stays closed until a consuming container restarts, so a secret changed in
Infisical never reaches a running pod. Applications that can reload a secret at runtime can opt into
seeing the new value by setting `reopenDuration` alongside `windowDuration`:

```yaml
  parameters:
    windowDuration: "5m"
    reopenDuration: "2m"
```

| Parameter        | Default | Meaning                                                                                                   |
|------------------|---------|-----------------------------------------------------------------------------------------------------------|
| `windowDuration` | unset   | How long after its consuming containers start a pod is served its secrets. Unset serves them for its life. |
| `reopenDuration` | unset   | How long a closed window reopens after a mounted secret changes. Requires `windowDuration`. Unset never reopens. |

While the window is closed, every republish asks Infisical for the current state of the configured
entries and compares it with what the pod last received. The comparison uses Infisical's own metadata,
the secret's id and version number, never the value; for a folder entry that is the set of keys and
each key's version, so adding or removing a key counts as a change. When something differs, the
secrets are served again, the `.infisical-read-window-closed` marker disappears, and after
`reopenDuration` the window closes as before. A change made during a reopen restarts it, so the latest
value always gets the full duration. A container restart still opens the normal start window and
clears any reopen in progress.

What a pod last received is not kept by the provider, which holds no per-pod state. It is the list of
object versions returned on the previous mount, which the driver records in the pod's
SecretProviderClassPodStatus. The provider reads that record back (the chart grants this with
`readWindow.enabled=true`), or uses the versions the driver sends with the request when it does.
While closed, the response keeps reporting the delivered versions plus an `..infisical-reopened-at`
entry holding when the current reopen started, so the state survives provider restarts.

Weigh these before enabling it:

- **Each change reopens the files on every pod mounting it**, for about `reopenDuration` rounded up to
  the next republish. That is the same exposure as the start window, triggered by the change instead of
  a restart.
- **Whoever can write the secret in Infisical can trigger a reopen**, by saving it, even without
  changing the value: any write bumps the version.
- **A closed pod now costs one Infisical read per republish**, instead of none. A short-lived cache of
  listings (30 s by default, `-change-check-cache-ttl`, `0` disables it) shares one read between the
  pods of a node that use the same machine identity and, under Kubernetes auth, the same namespace,
  service account and audience, since Infisical's answer can differ between those. The cache holds
  ids, keys and version numbers only, never values.
- **A failed check never fails the mount and never reopens.** The pod keeps its closed files and its
  previous versions, so a change made during an outage is still picked up once Infisical answers. Failed
  checks are counted in `infisical_csi_provider_change_check_errors_total`.
- **Upgrading does not reopen anything.** Pods mounted by a provider without change checks, or before
  their class set `reopenDuration`, carry versions that cannot be trusted as a baseline, so the current
  state is adopted without reopening. A change made before that first check is not delivered until
  the container restarts or the secret changes again.
- If a pod mounts the same class in two volumes, the driver keeps one record for both, so the
  provider cannot tell what each volume received and never reopens them.

## AWS authentication

`authMethod: "aws"` logs in by signing an `sts:GetCallerIdentity` with the credentials the provider
already has on the node, rather than forwarding the pod's service account token.

```yaml
  parameters:
    authMethod: "aws"
    identityId: "<machine identity with AWS Auth configured>"
```

The provider needs AWS credentials of its own, and the machine identity's AWS Auth config has to trust
that principal. Prefer IRSA over the node instance profile, since it scopes the credential to this
provider rather than to everything on the node; set the role on `serviceAccount.annotations` in the
chart.

One tradeoff to weigh, because it is not a like-for-like swap. Under Kubernetes auth, Infisical
validates the *pod's* token, so an identity configured for one namespace and service account cannot be
used from another. Under AWS auth the provider signs with its own credentials, identical for every pod
on the node, and the pod contributes nothing to the decision: anyone who can create a
SecretProviderClass can name any machine identity whose AWS Auth config trusts that principal. Scope
those identities narrowly.

Kubernetes auth requires Infisical to validate the pod's token by calling TokenReview against the
cluster API server. That is not always possible: on a cluster whose API endpoint resolves to a private
address, Infisical refuses it outright with `Local IPs not allowed as URL`, which leaves the provider
unusable. AWS auth has no such requirement, since nothing has to reach back into the cluster.

Omitting `authMethod`, or setting it to `kubernetes`, keeps the previous behaviour.

## Metrics

Prometheus metrics are served on `/metrics` of the health port (`-health-port`, 8080 by default).
`infisical_csi_provider_mount_errors_total{namespace, pod}` counts failed mounts. A failed mount leaves
the previously written files in place, so a read window that should have closed stays open until a
mount succeeds again. `infisical_csi_provider_reopened_windows_total{namespace, pod}` counts windows
reopened because a mounted secret changed, and `infisical_csi_provider_change_check_errors_total{namespace, pod}`
counts change checks that failed while a window was closed. The chart creates a PodMonitor with `metrics.podMonitor.enabled=true`.

## Troubleshooting

To troubleshoot issues with the Infisical CSI provider, refer to the logs of the Infisical CSI provider running on the same node as your pod.

  ```bash
  kubectl logs infisical-csi-provider-7x44t
  ```

You can also refer to the logs of the secrets store CSI driver. Modify the command below with the appropriate pod and namespace of your secrets store CSI driver installation.

  ```bash
  kubectl logs csi-secrets-store-csi-driver-7h4jp -n=kube-system
  ```
