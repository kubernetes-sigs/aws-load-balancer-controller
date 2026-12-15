## Background

A QUIC connection is identified by its **Connection ID (CID)**, not by the client's IP and port —
which is what lets a session survive a network change. To route a QUIC packet, a load balancer
reads a *server ID* out of the CID and maps it to the target that owns the connection.

By default that server ID travels in the clear, leaking how many targets sit behind the load
balancer and which one a connection is pinned to. **QUIC CID encryption** closes that gap: the QUIC
server encrypts the server ID inside the connection ID and the Network Load Balancer decrypts it to
route. Both sides need the same key, which the load balancer owns — when you create a CID-encrypted
QUIC target group, NLB creates, manages and rotates the key in AWS Secrets Manager. This guide
shows how to deliver that key to your QUIC server pods.

The CID carries a 3-bit field naming which key encrypted it: `000` is plaintext (unencrypted),
`001`–`110` select one of six key slots. Whether a pod without a key keeps serving `000` or stops
serving QUIC depends on its server's `unencrypted_mode` setting; this guide's sample sets
`unencrypted_mode: false`, so a pod without a key does not serve.

## Solution Overview

This solution will:

- Enable a namespace for QUIC server-ID and CID-key injection
- Install the Secrets Store CSI driver and the AWS provider, which deliver the key to pods
- Grant pods permission to read the NLB-managed key, using IRSA or EKS Pod Identity
- Set up an NLB with a QUIC listener and a **CID-encrypted** target group
- Have the controller mount the key into your QUIC server containers automatically
- Verify the key landed and that traffic flows

## Prerequisites

✅  Kubernetes Cluster Provisioned

✅  [AWS Load Balancer Controller](https://kubernetes-sigs.github.io/aws-load-balancer-controller/latest/deploy/installation/) Installed

✅  A working QUIC setup — start from the [QUIC use case guide](../quic/index.md), which covers the
QUIC listener, server-ID injection and the Envoy server. This guide only adds CID encryption on top

✅  [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/) and the
[AWS Secrets Manager provider (ASCP)](https://github.com/aws/secrets-store-csi-driver-provider-aws) installed

✅  An IAM identity your pods can use to read the key — IRSA or EKS Pod Identity

## How the key reaches your pods

```
Service (encryption on)
  └─> controller creates a CID-encrypted QUIC target group
        └─> NLB creates + manages the key in Secrets Manager
              └─> key ARN appears on TargetGroupBinding .status.quicCidEncryption.secretArn
                    └─> controller creates a SecretProviderClass named <service>-<port>-quic-cid
                          └─> pod webhook injects a CSI volume + mount + env var into your
                              QUIC containers at admission
                                └─> ASCP fetches the key using the POD's identity
                                      └─> key appears as files in the mount path
```

The controller **never reads the key**. It only passes the ARN to a SecretProviderClass; ASCP
fetches the secret using your pod's own identity. So the pod's service account needs
`secretsmanager:GetSecretValue`, and the controller does not.

The controller's own role does need `secretsmanager:CreateSecret` on `elasticloadbalancing-nlb!*`,
because `CreateTargetGroup` with encryption enabled creates the key on the caller's behalf and fails
without the permission.

The injection happens at **pod admission**, so only newly created pods get a mount. Enabling
encryption on an existing Service does not retrofit running pods — you must roll them.

!!! note "Apply the Service before the pods"
    The webhook resolves the key from a selector-matching Service at admission, so apply the
    Service first and the Deployment second. Applying both at once can admit pods before the
    Service object exists — the webhook finds no encryption-enabled Service and the pods start
    keyless, with no error. If that happens, roll the pods once the Service exists.

## Configure

### Configure Namespace

```
kubectl create ns quic-example
kubectl label namespace quic-example elbv2.k8s.aws/quic-server-id-inject=enabled
```

The `elbv2.k8s.aws/quic-server-id-inject=enabled` label gates **both** pod webhooks — server-ID
injection and CID key mounting. Without it, neither runs in that namespace.

### Install the Secrets Store CSI driver and ASCP

```
helm repo add secrets-store-csi-driver \
  https://kubernetes-sigs.github.io/secrets-store-csi-driver/charts
helm repo add aws-secrets-manager \
  https://aws.github.io/secrets-store-csi-driver-provider-aws

helm upgrade --install csi-secrets-store \
  secrets-store-csi-driver/secrets-store-csi-driver \
  --namespace kube-system \
  --set syncSecret.enabled=false \
  --set enableSecretRotation=true \
  --set rotationPollInterval=1h \
  --set-json 'tokenRequests=[{"audience":"sts.amazonaws.com"},{"audience":"pods.eks.amazonaws.com"}]'

helm upgrade --install secrets-provider-aws \
  aws-secrets-manager/secrets-store-csi-driver-provider-aws \
  --namespace kube-system \
  --set secrets-store-csi-driver.install=false
```

Three of those settings matter and are easy to miss:

- **`tokenRequests` is required.** Without it the driver cannot obtain a service account token to
  exchange for AWS credentials, and every mount fails with
  `CSI token error: serviceAccount.tokens not provided - ensure tokenRequests is configured in CSIDriver spec`.
  Include `sts.amazonaws.com` for IRSA and `pods.eks.amazonaws.com` for EKS Pod Identity. Listing
  both is harmless and lets you switch auth modes without reinstalling.
- **`enableSecretRotation=true`** makes the CSI driver re-fetch the mounted key periodically, so
  pods pick up the key after NLB rotates it. With it off, a pod keeps the key it first mounted and
  eventually holds a key NLB has rotated past. `rotationPollInterval` sets the re-fetch period
  (default two minutes); each re-fetch is a billed `GetSecretValue`, so `1h` is a good choice, well
  inside the key lifetime. See [Key rotation](#key-rotation).
- **`secrets-store-csi-driver.install=false`** on the ASCP chart stops it installing a second,
  different copy of the driver over the top of yours.

### Grant pods access to the key

The key lives in a Secrets Manager secret named `elasticloadbalancing-nlb!*`, created and owned by
NLB. Your pod's service account needs to read it. The permission policy is the same for both auth
modes:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"],
      "Resource": "arn:aws:secretsmanager:*:*:secret:elasticloadbalancing-nlb!*"
    }
  ]
}
```

Create the service account both auth modes use:

```
kubectl -n quic-example create serviceaccount quic-key-reader
```

**IRSA (default).** Trust the cluster's OIDC provider for this namespace and service account, then
annotate it:

```
kubectl -n quic-example annotate serviceaccount quic-key-reader \
  eks.amazonaws.com/role-arn=arn:aws:iam::<account>:role/<your-key-reader-role>
```

**EKS Pod Identity.** Install the `eks-pod-identity-agent` addon, trust
`pods.eks.amazonaws.com` on the role (it needs both `sts:AssumeRole` **and** `sts:TagSession`),
create an association, and set the controller flag
`--quic-cid-encryption-use-pod-identity=true`:

```
aws eks create-addon --cluster-name <cluster> --addon-name eks-pod-identity-agent

aws eks create-pod-identity-association --cluster-name <cluster> \
  --namespace quic-example --service-account quic-key-reader \
  --role-arn arn:aws:iam::<account>:role/<your-key-reader-role>
```

The auth mode is a **cluster-wide** controller flag, not a per-Service setting. Turning it on
rewrites every managed SecretProviderClass, so every namespace that mounts a QUIC CID key needs an
association before you flip it.

### Deploy a QUIC server that reads the mounted key

Start from the Envoy deployment in the [QUIC use case guide](../quic/index.md). Three things change:
Envoy's `quic_lb` generator moves off unencrypted mode, a small sidecar renders the mounted key into
the SDS secret Envoy expects, and the pod uses the key-reader service account.

Do **not** add a volume or volumeMount for the key yourself. The controller injects the CSI volume,
the mount and the env var at admission. Mounting your own volume at the key mount path actively
prevents injection — see [Troubleshooting](#troubleshooting).

#### Create the SDS render script in a ConfigMap

ASCP writes the key to the mount path as **raw files**, while Envoy's
`quic_lb.encryption_parameters` expects an SDS `generic_secret`. Envoy cannot read the mounted files
directly, so a sidecar bridges the gap: it reads the mount, writes an SDS YAML to a volume shared
with Envoy, and re-renders when the key rotates. The controller's responsibility ends at the mounted
files.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: quic-lb-sds-render-script
  namespace: quic-example
data:
  render.sh: |
    #!/bin/sh
    set -eu
    KEY_FILE="${AWS_LBC_QUIC_CID_KEY_DIR}/quic_lb_key"
    SLOT_FILE="${AWS_LBC_QUIC_CID_KEY_DIR}/quic_lb_slot"
    VER_FILE="${AWS_LBC_QUIC_CID_KEY_DIR}/quic_lb_key_id"
    OUT_FILE="/etc/quic-lb-rendered/quic_lb_key.yaml"
    mkdir -p /etc/quic-lb-rendered

    # Read key + slot as one consistent snapshot. The CSI driver refreshes the three files
    # independently, so re-read the version and retry if it changed mid-read -- that guarantees
    # key and slot come from the same rotation. Sets KEY_B64, SLOT_RAW and SNAP_VER.
    read_snapshot() {
      while true; do
        v1=$(cat "$VER_FILE")
        KEY_B64=$(cat "$KEY_FILE")       # keyMaterial is base64 of the raw key -- pass through
        SLOT_RAW=$(cat "$SLOT_FILE")
        v2=$(cat "$VER_FILE")
        [ "$v1" = "$v2" ] && { SNAP_VER="$v2"; return; }
      done
    }

    render() {
      read_snapshot
      # slotIndex is a decimal string; configuration_version must be a single RAW BYTE (0-6),
      # built with octal escape expansion (portable to busybox; "\x03" produces "x03" instead).
      SLOT_B64=$(printf "\\$(printf '%03o' "$SLOT_RAW")" | base64 | tr -d '\n')

      cat > "$OUT_FILE.tmp" <<EOF
    resources:
      - "@type": "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret"
        name: quic_lb
        generic_secret:
          secrets:
            encryption_key:
              inline_bytes: ${KEY_B64}
            configuration_version:
              inline_bytes: ${SLOT_B64}
    EOF
      mv "$OUT_FILE.tmp" "$OUT_FILE"     # atomic swap; Envoy never reads a half-written file
      LAST="$SNAP_VER"                   # track the version we actually rendered
    }

    render
    # Re-render when the key version changes, keyed off the snapshot we last rendered.
    while true; do
      sleep 15
      CUR=$(cat "$VER_FILE" 2>/dev/null || echo "$LAST")
      if [ "$CUR" != "$LAST" ]; then
        render
        echo "rotation detected and re-rendered (version=$LAST)"
      fi
    done
```

Both of those comments encode mistakes that are easy to make and hard to debug: re-encoding
`keyMaterial` or emitting the slot as text produces a key or `configuration_version` that Envoy
rejects — `getAndValidateKeyAndVersion` requires a 16-byte key and a single-byte version below 7 —
so the listener keeps its previous key or never starts, rather than mis-routing.

#### Deploy Envoy with the render sidecar

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: envoy
  namespace: quic-example
spec:
  replicas: 2
  selector:
    matchLabels:
      app: envoy-app
  template:
    metadata:
      labels:
        app: envoy-app
      annotations:
        service.beta.kubernetes.io/aws-load-balancer-quic-enabled-containers: envoy
        service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-enabled-containers: render-quic-lb-sds
    spec:
      serviceAccountName: quic-key-reader
      containers:
        - name: envoy
          image: envoyproxy/envoy:dev
          imagePullPolicy: Always
          args: ["--config-path", "/etc/envoy/envoy.yaml"]
          ports:
            - containerPort: 3000          # must match the Service's targetPort
              protocol: UDP
          volumeMounts:
            - name: envoy-config
              mountPath: /etc/envoy
            - name: quic-cert
              mountPath: /etc/envoy/secrets
            - name: rendered               # reads the SDS file the sidecar writes
              mountPath: /etc/quic-lb-rendered
        - name: render-quic-lb-sds
          image: public.ecr.aws/docker/library/busybox:latest
          command: ["/bin/sh", "/scripts/render.sh"]
          ports:
            - containerPort: 3000          # REQUIRED for the mount to be injected - see below
              protocol: TCP
          volumeMounts:
            - name: render-script
              mountPath: /scripts
            - name: rendered               # writes the SDS file Envoy reads
              mountPath: /etc/quic-lb-rendered
      volumes:
        - name: envoy-config
          configMap:
            name: envoy-config
        - name: render-script
          configMap:
            name: quic-lb-sds-render-script
        - name: quic-cert
          secret:
            secretName: quic-cert
        - name: rendered
          emptyDir: {}
```

Note what is **absent**: there is no volume or volumeMount for the QUIC CID key. The controller adds
those to `render-quic-lb-sds` at admission.

#### Add the render sidecar to the annotation

**The sidecar is the container that actually reads the key**, so it is the container that needs the
mount. Envoy never touches the CSI volume — it only reads the rendered SDS file from the shared
`emptyDir`. Envoy still appears in `...-quic-enabled-containers` because it needs the injected
`AWS_LBC_QUIC_SERVER_ID`.

Injection is **per container**, not per pod. The webhook mutates only the containers named in
`...-quic-cid-encryption-enabled-containers`. Leave the sidecar out of that list and it starts with
no CSI volume, no mount and no `AWS_LBC_QUIC_CID_KEY_DIR` — `render.sh` then fails on its first
`cat` of a path that does not exist, Envoy's SDS file is never written, and its QUIC listener never
becomes ready. Nothing reports a key problem, because from the controller's point of view everything
it was asked to do succeeded.

!!! warning "Being named in the annotation is not enough — the container must declare a matching port"
    The webhook pairs a container to a key by the container's **declared ports** against the
    Service's `targetPort`:

    - **numeric `targetPort`** (e.g. `targetPort: 3000`) — the container must declare that
      `containerPort`. Several containers may declare the same number, so both Envoy and the
      sidecar can match, as in the manifest above.
    - **named `targetPort`** (e.g. `targetPort: quic-http3`) — every container that declares a port
      with that name matches, so put the name on each container that needs the key (at least the
      sidecar).

    A container named in the annotation that declares **no** matching port is skipped, keylessly and
    quietly. The only trace is a controller log line:

    ```
    QUIC CID encryption container's declared containerPort matches no encryption target;
    starting keyless for this container
    ```

    This is the most common reason a correctly annotated sidecar has no mount.

#### Point Envoy at the rendered secret

Two changes to the `quic_lb` connection ID generator in your Envoy config. Turn off unencrypted
mode, and point the SDS config at the file the sidecar writes rather than the static fake key the
plain QUIC guide uses:

```yaml
            connection_id_generator_config:
              name: envoy.quic.connection_id_generator.quic_lb
              typed_config:
                '@type': type.googleapis.com/envoy.extensions.quic.connection_id_generator.quic_lb.v3.Config
                unencrypted_mode: false          # was true in the plain QUIC guide
                server_id_base64_encoded: true
                server_id:
                  environment_variable: AWS_LBC_QUIC_SERVER_ID
                nonce_length_bytes: 8
                encryption_parameters:
                  name: quic_lb
                  sds_config:
                    path_config_source:
                      path: /etc/quic-lb-rendered/quic_lb_key.yaml
```

The `name: quic_lb` here must match the `name: quic_lb` the render script emits in the SDS
resource, and the path must match the shared `emptyDir` mount.

!!! note "Keep the `node: {id, cluster}` block in your Envoy bootstrap"
    Envoy's SDS `generic_secret` API requires a node identity. The base QUIC config carries a
    top-level `node: {id, cluster}` block — keep it. Without it Envoy exits at startup with
    `GenericSecretSdsApi: node 'id' and 'cluster' are required`, so the QUIC listener never warms.

!!! note "Your server must answer the target group's health check"
    A QUIC target group health-checks over TCP by default (on the traffic port), so a UDP-only
    listener will not pass it — the base QUIC config serves a companion TCP listener on the same
    port for this, which you keep. The health check can also be pointed at another protocol or port.

!!! warning "Envoy does not fall back to unencrypted on a bad key"
    With `unencrypted_mode: false`, Envoy's QUIC listener warms but will not serve if the key is
    missing or invalid. A broken mount therefore shows up as **pod unavailability**, not as traffic
    silently falling back to plaintext connection IDs. That is the safe failure direction, but it
    does mean the render sidecar is on the critical path for the listener becoming ready.

### Create the CID-encrypted NLB

```
apiVersion: v1
kind: Service
metadata:
  annotations:
    service.beta.kubernetes.io/aws-load-balancer-disable-nlb-sg: "true"
    service.beta.kubernetes.io/aws-load-balancer-nlb-target-type: ip
    service.beta.kubernetes.io/aws-load-balancer-scheme: internet-facing
    service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports: "443"
    service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption: "true"
  name: quic-service
  namespace: quic-example
spec:
  loadBalancerClass: service.k8s.aws/nlb
  ports:
  - name: http3
    port: 443
    protocol: UDP
    targetPort: 3000
  selector:
    app: envoy-app
  type: LoadBalancer
```

CID encryption **cannot be changed after the target group is created**. Any enable↔disable
transition therefore **replaces the target group**, on both the Service and the Gateway surface.

Importantly, *removing* the setting disables encryption **only if nothing else still sets it**.
Deleting the `...-quic-cid-encryption` annotation on a Service disables it. On the Gateway path,
`TargetGroupConfiguration` values are **merged** across GatewayClass- and Gateway-level
configurations, so clearing `quicCidEncryption` in one place can inherit `enabled: true` from a
lower-priority configuration and leave encryption on. To disable on the Gateway path, set
`enabled: false` explicitly in the winning configuration rather than relying on an absent value.

## Configure using the Gateway API

If you provision your NLB through the Gateway API instead of a `LoadBalancer` Service, encryption is
enabled on `TargetGroupConfiguration` rather than with the Service annotation. Everything from
[Configure](#configure) above still applies — the namespace label, the CSI driver, the IAM identity
and the pod annotations are identical. Only the load balancer and target group plumbing differs.

!!! warning "You must still annotate the backing Service"
    This is the single most common mistake on the Gateway path, so it comes first rather than last.

    `TargetGroupConfiguration` enables encryption on the target group and gets a
    SecretProviderClass created. But the **pod key-mount webhook resolves its targets only from
    Service annotations.** With Gateway-only configuration you end up with a SecretProviderClass
    that no pod ever mounts, so your pods run keyless. With the sample's `unencrypted_mode: false` a
    keyless pod does not serve QUIC, so this surfaces as pod unavailability.

    Set **both**:

    - on `TargetGroupConfiguration`: `quicCidEncryption.enabled: true`
    - on the backing Service: `aws-load-balancer-quic-cid-encryption: "true"` **and**
      `aws-load-balancer-quic-enabled-ports`

    The Service does **not** need to be `type: LoadBalancer` for this. A `ClusterIP` Service
    carrying those annotations is enough to drive pod key mounting, because the webhook only reads
    the annotations, the selector and the ports.

### 1. GatewayClass and Gateway with a UDP listener

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: aws-nlb-gateway-class
spec:
  controllerName: gateway.k8s.aws/nlb
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: quic-cid-gateway
  namespace: quic-example
spec:
  gatewayClassName: aws-nlb-gateway-class
  infrastructure:
    parametersRef:
      group: gateway.k8s.aws
      kind: LoadBalancerConfiguration
      name: quic-cid-lbc
  listeners:
    - name: udp-listener
      port: 8443
      protocol: UDP
      allowedRoutes:
        namespaces:
          from: Same
```

### 2. LoadBalancerConfiguration — upgrade the UDP listener to QUIC

`quicEnabled` is what turns the UDP listener into a QUIC listener. Without it there is no QUIC
target group for encryption to apply to.

```yaml
apiVersion: gateway.k8s.aws/v1
kind: LoadBalancerConfiguration
metadata:
  name: quic-cid-lbc
  namespace: quic-example
spec:
  scheme: internet-facing
  # QUIC does not work with an NLB frontend security group
  disableSecurityGroup: true
  listenerConfigurations:
    - protocolPort: UDP:8443
      quicEnabled: true
```

### 3. TargetGroupConfiguration — enable CID encryption

```yaml
apiVersion: gateway.k8s.aws/v1
kind: TargetGroupConfiguration
metadata:
  name: quic-cid-tgc
  namespace: quic-example
spec:
  targetReference:
    name: quic-cid-svc
  defaultConfiguration:
    targetType: ip
    quicCidEncryption:
      enabled: true
    # optional; omit for LBCManaged
    quicCidEncryptionKeyDelivery:
      mode: LBCManaged
```

`targetType: ip` is required. The controller rejects instance targets for QUIC target groups.

### 4. The backing Service — with the annotations from the warning above

```yaml
apiVersion: v1
kind: Service
metadata:
  name: quic-cid-svc
  namespace: quic-example
  annotations:
    service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports: "8443"
    service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption: "true"
spec:
  type: ClusterIP
  selector:
    app: envoy-app
  ports:
    - name: quic
      port: 8443
      targetPort: 3000
      protocol: UDP
```

### 5. UDPRoute — attach the Service to the listener

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: UDPRoute
metadata:
  name: quic-cid-route
  namespace: quic-example
spec:
  parentRefs:
    - name: quic-cid-gateway
      sectionName: udp-listener
  rules:
    - backendRefs:
        - name: quic-cid-svc
          port: 8443
```

Your pod deployment is unchanged from the Service path — same two pod annotations, same
`serviceAccountName`, same injected mount.

### Cross-namespace Gateways

The Gateway, the route and the backing Service do not have to share a namespace. Pod key mounting
is unaffected by where the Gateway lives or by `ReferenceGrant` state, because the webhook resolves
the key purely from Services in the **pod's own** namespace. Put the Service annotations in the
namespace where the pods run.

## Configure using a TargetGroupBinding

The Service and Gateway paths both have the controller create the target group for you. If you
already have a CID-encrypted QUIC target group — built by CloudFormation, the console or the CLI —
you adopt it with a `TargetGroupBinding` instead. Because CID encryption is create-time only, this
is also the only way to put an *existing* encrypted target group behind a Kubernetes Service.

### Two independent switches

Adopting an encrypted target group needs settings in two places, and they do different jobs:

| What you set | Where | What it causes |
|---|---|---|
| `spec.targetGroupProtocol: QUIC` or `TCP_QUIC` | the TargetGroupBinding | the controller reads the target group's encryption state back from the load balancer and publishes `status.quicCidEncryption.secretArn`, which is what makes it create the SecretProviderClass |
| `aws-load-balancer-quic-cid-encryption: "true"` plus `aws-load-balancer-quic-enabled-ports` | the Service named in `serviceRef` | the pod webhook injects the key mount into your containers |
| `...-quic-cid-encryption-enabled-containers` | the pod template | which containers get the mount |

!!! warning "The TargetGroupBinding alone gets you a key nobody mounts"
    Setting only the TargetGroupBinding produces a SecretProviderClass and a correct
    `status.quicCidEncryption`, and then stops. The pod key-mount webhook resolves its targets by
    listing **Services** in the pod's namespace and reading their annotations — it never looks at
    TargetGroupBindings. Without the Service annotations your pods run keyless, exactly as on the
    Gateway path — and with `unencrypted_mode: false` a keyless pod does not serve QUIC.

!!! note "`targetGroupProtocol` is usually defaulted for you"
    You normally don't set `targetGroupProtocol`: the mutating webhook reads the bound target
    group's protocol from AWS at admission and fills it in. Set it explicitly only if the webhook
    cannot resolve the target group. What stops the readback is a **non-QUIC** value; and a value
    that **mismatches** the real target group is rejected at admission with
    `TargetGroup <arn> protocol differs (got <yours>, expected <actual>)`.

### The Service

A `ClusterIP` Service is enough. It exists to give the binding a `serviceRef` and to carry the
annotations the pod webhook reads; it provisions no load balancer of its own.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: quic-tgb-svc
  namespace: quic-example
  annotations:
    service.beta.kubernetes.io/aws-load-balancer-quic-enabled-ports: "443"
    service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption: "true"
spec:
  type: ClusterIP
  selector:
    app: envoy-app
  ports:
    - name: http3
      port: 443
      targetPort: 3000
      protocol: UDP
```

The port you list in `aws-load-balancer-quic-enabled-ports` must be the same Service port the
binding's `serviceRef.port` names. The two sides derive the SecretProviderClass name
`<service>-<port>-quic-cid` independently — the controller from `serviceRef`, the webhook from the
annotation — so if they disagree your pods mount a SecretProviderClass that was never created.

### The TargetGroupBinding

```yaml
apiVersion: elbv2.k8s.aws/v1beta1
kind: TargetGroupBinding
metadata:
  name: quic-tgb-external-encrypted
  namespace: quic-example
spec:
  serviceRef:
    name: quic-tgb-svc
    port: 443
  targetGroupARN: <arn-of-your-cid-encrypted-target-group>
  targetType: ip
  targetGroupProtocol: TCP_QUIC     # or QUIC; required, and must match the target group
  vpcID: vpc-xxxxxxxx
  networking:                       # externally managed no-SG NLB: LBC can't derive backend rules
    ingress:
    - from:
      - ipBlock:
          cidr: 0.0.0.0/0
      ports:
      - protocol: TCP               # NLB health check
        port: 3000
      - protocol: UDP               # QUIC traffic
        port: 3000
  # optional - omitting the block means LBCManaged
  quicCidEncryptionKeyDelivery:
    mode: LBCManaged
```

`targetType: ip` is required. The controller rejects instance targets for QUIC with
`QUIC protocol is not supported for Instance target types.`

The `spec.networking.ingress` block matters specifically for an **externally managed, no-security-group NLB** —
QUIC NLBs are created with the security group disabled. Without a load balancer security group,
LBC cannot derive the backend security-group rules it adds automatically for Service- and
Gateway-managed NLBs, so the target security group blocks the health check and targets go
`unhealthy` (`Target.FailedHealthChecks`) with no traffic. Open the target port for both **TCP**
(the health check) and **UDP** (QUIC traffic). LBC-created Service and Gateway NLBs configure this
for you; the externally managed path does not. Match the port to your pods' `targetPort` (here `3000`).

Your pod deployment is unchanged from the Service path — same two pod annotations, same
`serviceAccountName`, same injected mount.

### Verify

The binding should report the key, and the controller should have created the SecretProviderClass:

```
kubectl -n quic-example get targetgroupbinding quic-tgb-external-encrypted \
  -o jsonpath='{.status.quicCidEncryption}{"\n"}'

kubectl -n quic-example get secretproviderclass
# NAME
# quic-tgb-svc-443-quic-cid
```

An empty `status.quicCidEncryption` is also expected until the first backend pod is `Ready`. If it
stays empty after that, the target group isn't QUIC/`TCP_QUIC` (or `targetGroupProtocol` was set to
a non-QUIC value). A SecretProviderClass that exists
while your pods have no mount means the Service annotations are missing — see
[Troubleshooting](#troubleshooting).

For the full field reference, including the status fields and a `CustomerManaged` sample, see the
[TargetGroupBinding guide](../../targetgroupbinding/targetgroupbinding.md#quic-cid-encryption).

## CustomerManaged key delivery

By default (`LBCManaged`) the controller delivers the key for you via the Secrets Store CSI driver.
In `CustomerManaged` mode it steps out of that job: NLB still creates, owns and rotates the key, and
the controller still tells you where it is, but **getting the key into your pods becomes your
responsibility**.

Reach for it when you already have a secret-delivery path you trust — External Secrets Operator, a
Vault sidecar, your own SecretProviderClass, or an app that fetches from Secrets Manager with the
AWS SDK — or when you need the key in a different location or format than the controller's, or when
you do not want the CSI driver as a dependency at all.

### What the controller does and does not do

| The controller still | The controller no longer |
|---|---|
| Creates the CID-encrypted target group (Service and Gateway paths), so NLB creates and manages the key | Creates a SecretProviderClass |
| Publishes the key ARN on `TargetGroupBinding.status.quicCidEncryption.secretArn` | Delivers the key to your pods |
| Reports `secretStatus` / `reason` | Re-delivers the key when NLB rotates it |
| Deletes a SecretProviderClass it previously managed, when you switch to this mode | Removes the pod annotation for you |

!!! danger "You must remove the pod annotation"
    Key-delivery mode gates **only whether the controller creates the SecretProviderClass**. The pod
    key-mount webhook has no key-delivery awareness at all — it decides purely from the pod's
    `...-quic-cid-encryption-enabled-containers` annotation plus a selector-matching Service with
    `...-quic-cid-encryption: "true"`.

    So if you switch to `CustomerManaged` and leave the pod annotation in place, the webhook keeps
    injecting a CSI volume that references `<service>-<port>-quic-cid` — a SecretProviderClass the
    controller has just deleted. Newly admitted pods then fail to start:

    ```
    MountVolume.SetUp failed for volume "aws-lbc-quic-cid-<hash>" :
      rpc error: code = Unknown desc = ... SecretProviderClass <service>-<port>-quic-cid not found
    ```

    Remove `service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-enabled-containers`
    from the pod template as part of the same change. Pods then start keyless, and your own delivery
    mechanism supplies the key.

### Enable it

On the Service path, the value is a JSON object:

```
service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption: "true"
service.beta.kubernetes.io/aws-load-balancer-quic-cid-encryption-key-delivery: '{"mode":"CustomerManaged"}'
```

On the Gateway path, a typed field:

```yaml
spec:
  defaultConfiguration:
    quicCidEncryption:
      enabled: true
    quicCidEncryptionKeyDelivery:
      mode: CustomerManaged
```

### Read the key ARN

The ARN on `TargetGroupBinding` status is the entire contract between the controller and you:

```
kubectl -n quic-example get targetgroupbinding \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.quicCidEncryption.secretArn}{"\n"}{end}'
```

The ARN appears in the `TargetGroupBinding` status after the controller reconciles, so poll rather
than reading once. An empty `secretArn` means encryption is not (yet) enabled, or the first backend
pod is not yet `Ready`.

The secret's fields (`keyMaterial`, `slotIndex`, `versionId`), the read policy your delivery
mechanism needs, and switching between modes are documented in the
[TargetGroupBinding guide](../../targetgroupbinding/targetgroupbinding.md#quic-cid-encryption).

### Rotation is now your responsibility

NLB rotates the key on its own schedule, advancing through the six slots. In `LBCManaged` mode the
CSI driver's periodic re-fetch handles this when the driver was installed with
`enableSecretRotation=true`. In `CustomerManaged` mode nothing does it for you.

If your delivery runs once at pod start, the pod keeps its original key and slot for its whole
lifetime. It will keep working while that slot is still valid, then start failing to decrypt once
NLB has cycled past it — with no Kubernetes-level signal. Either re-fetch periodically (External
Secrets Operator's `refreshInterval`, a sidecar that polls, an SDK client that re-reads), or roll
pods well inside the rotation window. See [Key rotation](#key-rotation).

## Considerations

- **Don't register a target in more than one target group that uses QUIC connection ID encryption.**
  A target — a pod endpoint (`IP:port`) served by one container — takes a single key, because that
  container's QUIC server stamps connection IDs with one key. This is **per container, not per pod**: a pod
  whose containers back different Services on different ports gets an independent key per container.
  If two encryption-enabled Services select the **same** container port, the webhook logs
  `QuicKeyConflict` and starts that container without a key; resolve it by narrowing one Service's
  selector or changing its `targetPort`, then re-admit the pod.
- **One QUIC (or TCP_QUIC) listener per NLB**, and therefore one QUIC target group per load
  balancer. Listing several ports in `aws-load-balancer-quic-enabled-ports` builds a valid model
  but NLB rejects the second QUIC listener — use one QUIC port.

## Reference

The Service annotations, key-delivery modes, pod annotations, Gateway `TargetGroupConfiguration`
fields and `TargetGroupBinding.status.quicCidEncryption` are documented on the reference pages:
[Service annotations](../../service/annotations.md),
[TargetGroupConfiguration](../../gateway/targetgroupconfig.md) and
[TargetGroupBinding](../../targetgroupbinding/targetgroupbinding.md#quic-cid-encryption).

### What gets injected

For each matched `(Service, port)` target, the webhook injects:

| Item | Value |
|---|---|
| CSI volume | `aws-lbc-quic-cid-<hash>`, driver `secrets-store.csi.k8s.io`, referencing SecretProviderClass `<service>-<port>-quic-cid` |
| Mount path | `/etc/aws-lbc/quic-cid` (configurable) |
| Env var | `AWS_LBC_QUIC_CID_KEY_DIR`, set to the mount path (configurable) |

Files in the mount path:

| File | Source field in the secret |
|---|---|
| `quic_lb_key` | `keyMaterial` — the encryption key |
| `quic_lb_slot` | `slotIndex` — which of the six key slots this key occupies |
| `quic_lb_key_id` | `versionId` — the secret version the key came from |

The volume name is derived from a hash of `<service>:<port>`, so a pod with two containers backed
by two different Services gets **two independent volumes** and no cross-mounting. The SecretProviderClass
name `<service>-<port>-quic-cid` is deliberately predictable so you can find it with `kubectl`.

### Controller flags

| Flag | Default | Meaning |
|---|---|---|
| `--quic-environment-variable-name` | `AWS_LBC_QUIC_SERVER_ID` | Env var carrying the injected QUIC server ID. |
| `--quic-cid-key-mount-path` | `/etc/aws-lbc/quic-cid` | Directory the key is mounted at inside QUIC containers. |
| `--quic-cid-key-dir-environment-variable-name` | `AWS_LBC_QUIC_CID_KEY_DIR` | Env var pointing at that directory. |
| `--quic-cid-encryption-use-pod-identity` | `false` | `false` = IRSA, `true` = EKS Pod Identity. Written into every managed SecretProviderClass. |

All four are **global**, not per-target. The first three affect only **newly admitted** pods — they
control what the webhook injects at admission, so existing pods keep the values they were admitted
with. `--quic-cid-encryption-use-pod-identity` is different: it is written into every managed
SecretProviderClass, so flipping it rewrites existing SecretProviderClasses on the next reconcile and
changes the auth mode for already-running pods. Create the Pod Identity associations in every
namespace that mounts a QUIC CID key **before** you flip it.

## Verify

Confirm the target group is encrypted and the key secret exists:

```
kubectl -n quic-example get targetgroupbinding \
  -o jsonpath='{.items[0].status.quicCidEncryption}{"\n"}'
```

Confirm the SecretProviderClass was created with the expected name:

```
kubectl -n quic-example get secretproviderclass
# NAME
# quic-service-443-quic-cid
```

Confirm the key reached the pod:

```
kubectl -n quic-example exec <pod> -c render-quic-lb-sds -- ls -l /etc/aws-lbc/quic-cid
# quic_lb_key
# quic_lb_key_id
# quic_lb_slot

kubectl -n quic-example exec <pod> -c render-quic-lb-sds -- printenv AWS_LBC_QUIC_CID_KEY_DIR
# /etc/aws-lbc/quic-cid
```

Confirm traffic still flows:

```
curl --http3 https://$LB_DNS -k
h3 success!
```

To confirm connection IDs are genuinely **encrypted**, capture QUIC packets and read the top three
bits of the first byte of the connection ID: `000` is plaintext, `001`–`110` identify the key slot
in use. The slot there should match the contents of `quic_lb_slot`.

## Key rotation

NLB rotates the encryption key on its own, advancing through the six slots. Pods pick up the new key
only if the Secrets Store CSI driver was installed with `enableSecretRotation=true`, which makes it
re-fetch mounted secrets periodically (default every two minutes); your QUIC server then needs to
reload the key, which is what the SDS render sidecar is for.

With rotation **disabled**, an already-mounted pod keeps the key and slot it started with
indefinitely. Nothing in Kubernetes reports this. The pod keeps working while the old slot is still
valid, but once NLB has cycled past six slots that pod's connection IDs will stop decrypting. Either
enable rotation, or make sure pods are rolled well inside the rotation window.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Pod stuck in `ContainerCreating`, `FailedMount` | ASCP can't fetch the secret (the event names the ARN). Check the pod's service account has `secretsmanager:GetSecretValue`, the IRSA annotation or Pod Identity association exists, and `tokenRequests` was set when the driver was installed. Fixing the permission converges the pod in place. |
| Pod runs but has no key mount | Check, in order: the namespace label `elbv2.k8s.aws/quic-server-id-inject=enabled`; `...-quic-cid-encryption-enabled-containers` on the pod template naming that container; an encryption-enabled Service selects the pod and matches its port; only one such Service does (otherwise `QuicKeyConflict`); the pod was admitted after encryption was enabled (roll it otherwise); nothing is already mounted at the key path. |
| Pod `Running` but keyless, no event | A volume is already mounted at the key path, so the controller skipped injection (log: `...already has a volume mounted at the configured key mount path`). With `unencrypted_mode: false` the pod does not serve QUIC. Move the key with `--quic-cid-key-mount-path`. |
| No SecretProviderClass appears | The Secrets Store CSI driver's `SecretProviderClass` CRD is not installed. The controller fails open — target group encrypted, pods keyless — and records a `SecretsStoreCSIDriverMissing` warning event. Install the driver. |
| `invalid character 'C' looking for beginning of value` | The key-delivery annotation was a bare string; it must be a JSON object: `'{"mode":"CustomerManaged"}'`. |
