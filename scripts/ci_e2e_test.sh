#!/usr/bin/env bash

set -ueo pipefail
set -x

# shellcheck source=lib/iam.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/iam.sh"
# shellcheck source=lib/ecr.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/ecr.sh"
# shellcheck source=lib/eksctl.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/eksctl.sh"

# CI/CD environment
# If running in PROW, BUILD_ID will be the prow build ID.
BUILD_ID=${BUILD_ID:-"$RANDOM"}
PULL_NUMBER=${PULL_NUMBER:-"0"}
AWS_REGION=${AWS_DEFAULT_REGION:-"us-west-2"}

# Controller settings
LOCAL_GIT_VERSION=$(git describe --tags --always --dirty)
CONTROLLER_IMAGE_TAG=$LOCAL_GIT_VERSION
CONTROLLER_IMAGE_REPO="amazon/aws-load-balancer-controller"
CONTROLLER_IMAGE_NAME="" # will be fulfilled during build_push_controller_image

CONTROLLER_SA_NAMESPACE="kube-system"
CONTROLLER_SA_NAME="aws-load-balancer-controller"
CONTROLLER_IAM_POLICY_FILE="$(dirname "${BASH_SOURCE[0]}")/../docs/install/iam_policy.json"
CONTROLLER_IAM_POLICY_NAME="lb-controller-e2e-${PULL_NUMBER}-$BUILD_ID"
CONTROLLER_IAM_POLICY_ARN="" # will be fulfilled during setup_controller_iam_sa

# Cluster settings
EKSCTL_VERSION="v0.210.0"
CLUSTER_NAME="lb-controller-e2e-${PULL_NUMBER}-$BUILD_ID"
CLUSTER_VERSION=${CLUSTER_VERSION:-"1.32"}
CLUSTER_INSTANCE_TYPE="m5.xlarge"
CLUSTER_NODE_COUNT="4"
CLUSTER_KUBECONFIG=${CLUSTER_KUBECONFIG:-"/tmp/lb-controller-e2e/clusters/${CLUSTER_NAME}.kubeconfig"}

HELM_DIR="$(
  cd $(dirname "${BASH_SOURCE[0]}")/../helm
  pwd
)"

# QUIC CID encryption key delivery tests
#
# The driver version is derived from go.mod: the e2e framework compiles against
# sigs.k8s.io/secrets-store-csi-driver's Go types, so the chart version must match or the served
# CRD drifts from them. Chart version tracks app version 1:1, so stripping the "v" is the mapping.
# ASCP has no equivalent source (not a Go dep, no appVersion published), so it stays pinned.
ENABLE_QUIC_CID_TESTS=${ENABLE_QUIC_CID_TESTS:-"false"}
ENABLE_QUIC_CID_DELIVERY_TESTS=${ENABLE_QUIC_CID_DELIVERY_TESTS:-"false"}
SECRETS_STORE_CSI_DRIVER_VERSION=${SECRETS_STORE_CSI_DRIVER_VERSION:-"$(
  go -C "$(dirname "${BASH_SOURCE[0]}")/.." list -m -f '{{.Version}}' \
    sigs.k8s.io/secrets-store-csi-driver 2>/dev/null | sed 's/^v//'
)"}
ASCP_VERSION=${ASCP_VERSION:-"3.1.4"}
# Must match QuicCidKeyDeliveryNamespaceBaseName and keyReaderServiceAccountName in
# test/e2e/service/. Namespaces are generated per spec, so the trust policy wildcards this prefix.
QUIC_CID_NAMESPACE_BASE_NAME="quic-cid-e2e"
QUIC_CID_KEY_READER_SA_NAME="quic-key-reader"
QUIC_CID_KEY_READER_ROLE_NAME="lb-controller-e2e-quic-key-reader-${PULL_NUMBER}-$BUILD_ID"
QUIC_CID_KEY_READER_POLICY_NAME="lb-controller-e2e-quic-key-reader-${PULL_NUMBER}-$BUILD_ID"
QUIC_CID_KEY_READER_ROLE_ARN=""   # will be fulfilled during setup_quic_cid_key_reader_iam
QUIC_CID_KEY_READER_POLICY_ARN="" # will be fulfilled during setup_quic_cid_key_reader_iam

# Custom AWS endpoints for the test framework's AWS client, format "serviceID=URL,serviceID2=URL2".
# Must match the controller's --aws-api-endpoints, or the framework cannot see the load balancers
# it creates. Empty means production.
AWS_API_ENDPOINTS=${AWS_API_ENDPOINTS:-""}

# Certificate Management tests
ENABLE_CERT_MGMT_TESTS=${ENABLE_CERT_MGMT_TESTS:-"false"}
CONTROLLER_IAM_CERT_POLICY_FILE="$(dirname "${BASH_SOURCE[0]}")/../docs/install/iam_policy_acm_certs.json"
CONTROLLER_IAM_CERT_POLICY_NAME="lb-controller-e2e-certs-${PULL_NUMBER}-$BUILD_ID"
CONTROLLER_IAM_CERT_POLICY_ARN="" # will be fulfilled during setup_controller_iam_sa
ROUTE53_VALIDATION_DOMAIN=${ROUTE53_VALIDATION_DOMAIN:-""}
PCA_ARN=${PCA_ARN:-""}
PCA_KEY_ALGORITHMS=${PCA_KEY_ALGORITHMS:-"RSA_2048,EC_prime256v1,EC_secp384r1"}

#######################################
# Build and push ECR image for AWS Load Balancer Controller
#
# Globals:
#   AWS_REGION
#   CONTROLLER_IMAGE_REPO
#   CONTROLLER_IMAGE_TAG
#   CONTROLLER_IMAGE_NAME
# Arguments:
#   None
#######################################
build_push_controller_image() {
  if ! ecr::ensure_repository "${CONTROLLER_IMAGE_REPO}" "${AWS_REGION}"; then
    echo "unable to ensure ECR image repository" >&2
    return 1
  fi

  if ! ecr::login_repository "${CONTROLLER_IMAGE_REPO}" "${AWS_REGION}"; then
    echo "unable to login ECR image repository" >&2
    return 1
  fi

  CONTROLLER_IMAGE_NAME=$(ecr::name_image "${CONTROLLER_IMAGE_REPO}" "${CONTROLLER_IMAGE_TAG}" "${AWS_REGION}")
  if [[ $? -ne 0 ]]; then
    echo "unable to compute image name" >&2
    return 1
  fi

  if ecr::contains_image "${CONTROLLER_IMAGE_REPO}" "${CONTROLLER_IMAGE_TAG}" "${AWS_REGION}"; then
    echo "docker image ${CONTROLLER_IMAGE_REPO}:${CONTROLLER_IMAGE_TAG} already exists in ECR image repository. Skipping image build..."
    return 0
  fi

  echo "build and push docker image ${CONTROLLER_IMAGE_NAME}"
  make docker-push IMG=${CONTROLLER_IMAGE_NAME} IMG_PLATFORM=linux/amd64

  if [[ $? -ne 0 ]]; then
    echo "unable to build and push docker image" >&2
    return 1
  fi

  return 0
}

#######################################
# Setup test cluster
# Globals:
#   AWS_REGION
#   EKSCTL_VERSION
#   CLUSTER_NAME
#   CLUSTER_VERSION
#   CLUSTER_INSTANCE_TYPE
#   CLUSTER_NODE_COUNT
#   CLUSTER_KUBECONFIG
# Arguments:
#   None
#######################################
setup_cluster() {
  if ! eksctl::init "${EKSCTL_VERSION}"; then
    echo "unable to init eksctl" >&2
    return 1
  fi

  if ! eksctl::create_cluster "${CLUSTER_NAME}" "${AWS_REGION}" "${CLUSTER_VERSION}" "${CLUSTER_INSTANCE_TYPE}" "${CLUSTER_NODE_COUNT}" "${CLUSTER_KUBECONFIG}"; then
    echo "unable to create cluster ${CLUSTER_NAME}" >&2
    return 1
  fi

  return 0
}

#######################################
# Cleanup test cluster
# Globals:
#   AWS_REGION
#   CLUSTER_NAME
# Arguments:
#   None
#
#######################################
cleanup_cluster() {
  if ! eksctl::delete_cluster "${CLUSTER_NAME}" "${AWS_REGION}"; then
    echo "unable to delete cluster ${CLUSTER_NAME}" >&2
    return 1
  fi
}

#######################################
# Setup IAM role and Service Account for AWS Load Balancer Controller
#
# Globals:
#   AWS_REGION
#   CLUSTER_NAME
#   CONTROLLER_SA_NAMESPACE
#   CONTROLLER_SA_NAME
#   CONTROLLER_IAM_POLICY_NAME
#   CONTROLLER_IAM_POLICY_FILE
#   CONTROLLER_IAM_POLICY_ARN
# Arguments:
#   None
#######################################
setup_controller_iam_sa() {
  if [[ -z "${CONTROLLER_IAM_POLICY_ARN}" ]]; then
    echo "creating IAM policy for controller"

    CONTROLLER_IAM_POLICY_ARN=$(iam::create_policy "${CONTROLLER_IAM_POLICY_NAME}" "${CONTROLLER_IAM_POLICY_FILE}" "${AWS_REGION}")
    if [[ $? -ne 0 ]]; then
      echo "unable to create IAM policy for controller" >&2
      return 1
    fi

    echo "created IAM policy for controller: ${CONTROLLER_IAM_POLICY_ARN}"
  fi

  if [[ -z "${CONTROLLER_IAM_CERT_POLICY_ARN}" ]] && [[ "${ENABLE_CERT_MGMT_TESTS}" != "false" ]]; then
    echo "creating additional IAM policy for cert management feature"

    CONTROLLER_IAM_CERT_POLICY_ARN=$(iam::create_policy "${CONTROLLER_IAM_CERT_POLICY_NAME}" "${CONTROLLER_IAM_CERT_POLICY_FILE}" "${AWS_REGION}")
    if [[ $? -ne 0 ]]; then
      echo "unable to create cert IAM policy for controller" >&2
      return 1
    fi

    echo "created cert IAM policy for controller: ${CONTROLLER_IAM_CERT_POLICY_ARN}"

  fi

  CONTROLLER_IAM_POLICY_ARNS="${CONTROLLER_IAM_POLICY_ARN}"
  if [[ ! -z "${CONTROLLER_IAM_CERT_POLICY_ARN}" ]]; then
    CONTROLLER_IAM_POLICY_ARNS="${CONTROLLER_IAM_POLICY_ARN},${CONTROLLER_IAM_CERT_POLICY_ARN}"
  fi

  if ! eksctl::create_iamserviceaccount "${CLUSTER_NAME}" "${AWS_REGION}" "${CONTROLLER_SA_NAMESPACE}" "${CONTROLLER_SA_NAME}" "${CONTROLLER_IAM_POLICY_ARNS}"; then
    echo "unable to create IAM role and service account for controller" >&2
    return 1
  fi

  return 0
}

#######################################
# Cleanup IAM role and Service Account for AWS Load Balancer Controller
#
# Globals:
#   AWS_REGION
#   CONTROLLER_IAM_POLICY_ARN
# Arguments:
#   None
#######################################
cleanup_controller_iam_sa() {
  if [[ -n "${CONTROLLER_IAM_POLICY_ARN}" ]]; then
    echo "deleting IAM policy for controller"

    if ! iam::delete_policy "${CONTROLLER_IAM_POLICY_ARN}" "${AWS_REGION}"; then
      echo "unable to delete IAM policy for controller" >&2
      return 1
    fi

    echo "deleted IAM policy for controller: ${CONTROLLER_IAM_POLICY_ARN}"
  fi
}

#######################################
# Install the Secrets Store CSI driver and the AWS provider (ASCP)
#
# Both are required: the driver supplies the CSI machinery and the SecretProviderClass CRD, ASCP is
# the plugin that fetches from Secrets Manager. With the driver alone, every mount fails.
#
# Globals:
#   ENABLE_QUIC_CID_DELIVERY_TESTS
#   SECRETS_STORE_CSI_DRIVER_VERSION
#   ASCP_VERSION
#   CLUSTER_KUBECONFIG
# Arguments:
#   None
#######################################
setup_secrets_store_csi_driver() {
  if [[ "${ENABLE_QUIC_CID_DELIVERY_TESTS}" != "true" ]]; then
    echo "skipping Secrets Store CSI driver install"
    return 0
  fi

  # helm treats --version "" as "latest", which would install a driver newer than the Go types the
  # specs compile against.
  if [[ -z "${SECRETS_STORE_CSI_DRIVER_VERSION}" ]]; then
    echo "unable to derive the Secrets Store CSI driver version from go.mod" >&2
    echo "  expected a require line for sigs.k8s.io/secrets-store-csi-driver" >&2
    echo "  override with SECRETS_STORE_CSI_DRIVER_VERSION=x.y.z to proceed anyway" >&2
    return 1
  fi
  if [[ -z "${ASCP_VERSION}" ]]; then
    echo "ASCP_VERSION must be set" >&2
    return 1
  fi

  helm repo add secrets-store-csi-driver https://kubernetes-sigs.github.io/secrets-store-csi-driver/charts
  helm repo add aws-secrets-manager https://aws.github.io/secrets-store-csi-driver-provider-aws
  helm repo update secrets-store-csi-driver aws-secrets-manager

  # tokenRequests is required, not tuning: it is what makes the kubelet project a ServiceAccount
  # token into the driver's mount call, which ASCP needs to assume the pod's role. Omit it and
  # every mount fails with "CSI token error: serviceAccount.tokens not provided". Both audiences
  # are set so switching --quic-cid-encryption-use-pod-identity needs no reinstall. It falls to us
  # because install=false below suppresses the ASCP subchart that would otherwise set it.
  echo "installing Secrets Store CSI driver ${SECRETS_STORE_CSI_DRIVER_VERSION}"
  if ! helm upgrade --install csi-secrets-store \
    secrets-store-csi-driver/secrets-store-csi-driver \
    --kubeconfig "${CLUSTER_KUBECONFIG}" \
    --namespace kube-system \
    --version "${SECRETS_STORE_CSI_DRIVER_VERSION}" \
    --set syncSecret.enabled=false \
    --set enableSecretRotation=false \
    --set-json 'tokenRequests=[{"audience":"sts.amazonaws.com"},{"audience":"pods.eks.amazonaws.com"}]' \
    --wait --timeout 5m; then
    echo "unable to install Secrets Store CSI driver" >&2
    return 1
  fi

  # install=false stops the ASCP chart's floating "^1" driver dependency from installing a second,
  # newer driver over the pinned one above.
  echo "installing AWS Secrets and Configuration Provider ${ASCP_VERSION}"
  if ! helm upgrade --install secrets-provider-aws \
    aws-secrets-manager/secrets-store-csi-driver-provider-aws \
    --kubeconfig "${CLUSTER_KUBECONFIG}" \
    --namespace kube-system \
    --version "${ASCP_VERSION}" \
    --set 'secrets-store-csi-driver.install=false' \
    --wait --timeout 5m; then
    echo "unable to install ASCP" >&2
    return 1
  fi

  kubectl --kubeconfig="${CLUSTER_KUBECONFIG}" wait --for=condition=Ready pod \
    -l app=secrets-store-csi-driver-provider-aws -n kube-system --timeout=5m || return 1

  # The CRD must be Established before ginkgo starts. The e2e framework builds its client's
  # RESTMapper once in InitFramework, so a CRD created after that is invisible to tf.K8sClient for
  # the whole run and every key delivery spec would skip.
  kubectl --kubeconfig="${CLUSTER_KUBECONFIG}" wait --for condition=Established \
    crd/secretproviderclasses.secrets-store.csi.x-k8s.io --timeout=2m || return 1

  return 0
}

#######################################
# Create the IAM role test pods assume to read the managed QUIC CID encryption secret
#
# eksctl::create_iamserviceaccount cannot be used: it binds a role to one concrete
# namespace/ServiceAccount pair, but namespaces are generated at run time. The trust policy
# wildcards the sub claim on QUIC_CID_NAMESPACE_BASE_NAME instead, which is why that base name is
# distinct from NLBIPTestStack's — sharing it would widen the grant to unrelated specs.
#
# Deliberately not attached to the node instance role: that would let any pod on the node read
# every QUIC CID key via IMDS, and would let a key delivery spec pass with IRSA broken.
#
# Globals:
#   ENABLE_QUIC_CID_DELIVERY_TESTS
#   CLUSTER_NAME
#   AWS_REGION
#   QUIC_CID_NAMESPACE_BASE_NAME
#   QUIC_CID_KEY_READER_SA_NAME
#   QUIC_CID_KEY_READER_ROLE_NAME
#   QUIC_CID_KEY_READER_POLICY_NAME
#   QUIC_CID_KEY_READER_ROLE_ARN
#   QUIC_CID_KEY_READER_POLICY_ARN
# Arguments:
#   None
#######################################
setup_quic_cid_key_reader_iam() {
  if [[ "${ENABLE_QUIC_CID_DELIVERY_TESTS}" != "true" ]]; then
    echo "skipping QUIC CID key reader IAM setup"
    return 0
  fi

  local account_id oidc_issuer oidc_host work_dir
  account_id=$(aws sts get-caller-identity --region "${AWS_REGION}" --query Account --output text)
  oidc_issuer=$(aws eks describe-cluster --name "${CLUSTER_NAME}" --region "${AWS_REGION}" \
    --query 'cluster.identity.oidc.issuer' --output text)
  if [[ -z "${oidc_issuer}" || "${oidc_issuer}" == "None" ]]; then
    echo "cluster ${CLUSTER_NAME} has no OIDC issuer; IRSA is unavailable" >&2
    return 1
  fi
  oidc_host="${oidc_issuer#https://}"

  work_dir=$(mktemp -d)

  cat >"${work_dir}/trust.json" <<EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {
        "Federated": "arn:aws:iam::${account_id}:oidc-provider/${oidc_host}"
      },
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": {
          "${oidc_host}:aud": "sts.amazonaws.com"
        },
        "StringLike": {
          "${oidc_host}:sub": "system:serviceaccount:${QUIC_CID_NAMESPACE_BASE_NAME}-*:${QUIC_CID_KEY_READER_SA_NAME}"
        }
      }
    }
  ]
}
EOF

  cat >"${work_dir}/policy.json" <<EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "secretsmanager:GetSecretValue",
        "secretsmanager:DescribeSecret"
      ],
      "Resource": "arn:aws:secretsmanager:${AWS_REGION}:${account_id}:secret:elasticloadbalancing-nlb*"
    }
  ]
}
EOF

  QUIC_CID_KEY_READER_POLICY_ARN=$(iam::create_policy \
    "${QUIC_CID_KEY_READER_POLICY_NAME}" "${work_dir}/policy.json" "${AWS_REGION}")
  if [[ -z "${QUIC_CID_KEY_READER_POLICY_ARN}" ]]; then
    echo "unable to create QUIC CID key reader IAM policy" >&2
    return 1
  fi

  QUIC_CID_KEY_READER_ROLE_ARN=$(iam::create_role \
    "${QUIC_CID_KEY_READER_ROLE_NAME}" "${work_dir}/trust.json" "${AWS_REGION}")
  if [[ -z "${QUIC_CID_KEY_READER_ROLE_ARN}" ]]; then
    echo "unable to create QUIC CID key reader IAM role" >&2
    return 1
  fi

  if ! iam::attach_role_policy "${QUIC_CID_KEY_READER_ROLE_NAME}" \
    "${QUIC_CID_KEY_READER_POLICY_ARN}" "${AWS_REGION}"; then
    echo "unable to attach QUIC CID key reader IAM policy" >&2
    return 1
  fi

  echo "created QUIC CID key reader role: ${QUIC_CID_KEY_READER_ROLE_ARN}"
  return 0
}

#######################################
# Cleanup the QUIC CID key reader IAM role and policy
#
# Globals:
#   AWS_REGION
#   QUIC_CID_KEY_READER_ROLE_NAME
#   QUIC_CID_KEY_READER_ROLE_ARN
#   QUIC_CID_KEY_READER_POLICY_ARN
# Arguments:
#   None
#######################################
cleanup_quic_cid_key_reader_iam() {
  if [[ -n "${QUIC_CID_KEY_READER_ROLE_ARN}" ]]; then
    # The attached policy must be detached before the role can be deleted.
    if [[ -n "${QUIC_CID_KEY_READER_POLICY_ARN}" ]]; then
      iam::detach_role_policy "${QUIC_CID_KEY_READER_ROLE_NAME}" \
        "${QUIC_CID_KEY_READER_POLICY_ARN}" "${AWS_REGION}" || true
    fi
    iam::delete_role "${QUIC_CID_KEY_READER_ROLE_NAME}" "${AWS_REGION}" || true
  fi

  if [[ -n "${QUIC_CID_KEY_READER_POLICY_ARN}" ]]; then
    iam::delete_policy "${QUIC_CID_KEY_READER_POLICY_ARN}" "${AWS_REGION}" || true
  fi
}

#######################################
# Test ECR image for AWS Load Balancer Controller
# Globals:
#   AWS_REGION
#   CLUSTER_NAME
#   CLUSTER_KUBECONFIG
#   CONTROLLER_IMAGE_NAME
#   CONTROLLER_SA_NAMESPACE
#   CONTROLLER_SA_NAME
# Arguments:
#   None
#######################################
test_controller_image() {
  local cluster_vpc_id
  cluster_vpc_id=$(eksctl::get_cluster_vpc_id "${CLUSTER_NAME}" "${AWS_REGION}")
  if [[ $? -ne 0 ]]; then
    echo "unable to get cluster vpc id" >&2
    return 1
  fi

  AWS_ACCOUNT_ID=$(aws sts get-caller-identity --region ${AWS_REGION} --query Account --output text)
  S3_BUCKET=${S3_BUCKET:-"lb-controller-e2e-${AWS_ACCOUNT_ID}"}
  CERTIFICATE_ARN_PREFIX=arn:aws:acm:${AWS_REGION}:${AWS_ACCOUNT_ID}:certificate
  echo "updated the CERT_IDs"
  CERT_ID1="bfd3d659-90b9-489b-8961-6bf448492726"
  CERT_ID2="c9f12ef2-4bd6-4c0f-ac9d-94f7683042a7"
  CERT_ID3="10b8651f-708d-4a26-941a-db784610cd6e"
  CERTIFICATE_ARNS=${CERTIFICATE_ARNS:-"${CERTIFICATE_ARN_PREFIX}/${CERT_ID1},${CERTIFICATE_ARN_PREFIX}/${CERT_ID2},${CERTIFICATE_ARN_PREFIX}/${CERT_ID3}"}
  echo "creating s3 bucket $S3_BUCKET"
  aws s3api create-bucket --bucket $S3_BUCKET --region $AWS_REGION --create-bucket-configuration LocationConstraint=$AWS_REGION || true
  ginkgo -timeout 3h -v -p -r test/e2e -- \
    --kubeconfig=${CLUSTER_KUBECONFIG} \
    --cluster-name=${CLUSTER_NAME} \
    --aws-region=${AWS_REGION} \
    --aws-vpc-id=${cluster_vpc_id} \
    --helm-chart=${HELM_DIR}/aws-load-balancer-controller \
    --controller-image=${CONTROLLER_IMAGE_NAME} \
    --s3-bucket-name=${S3_BUCKET} \
    --certificate-arns=${CERTIFICATE_ARNS} \
    --enable-cert-tests=${ENABLE_CERT_MGMT_TESTS} \
    --route53-validation-domain=${ROUTE53_VALIDATION_DOMAIN} \
    --pca-arn=${PCA_ARN} \
    --pca-key-algorithms="${PCA_KEY_ALGORITHMS}" \
    --enable-quic-cid-tests=${ENABLE_QUIC_CID_TESTS} \
    --enable-quic-cid-delivery-tests=${ENABLE_QUIC_CID_DELIVERY_TESTS} \
    --quic-cid-key-reader-role-arn=${QUIC_CID_KEY_READER_ROLE_ARN} \
    --aws-api-endpoints="${AWS_API_ENDPOINTS}"
}

#######################################
# Dump controller logs
# Globals:
#   None
# Arguments:
#   None
#######################################
dump_controller_logs() {
  kubectl --kubeconfig=${CLUSTER_KUBECONFIG} logs --tail=-1 -l app.kubernetes.io/name=aws-load-balancer-controller -n kube-system
}

#######################################
# Cleanup resources
# Globals:
#   None
# Arguments:
#   None
#######################################
cleanup() {
  sleep 60
  dump_controller_logs || true
  # Each step runs even when an earlier one fails. Under `set -e` a failing cleanup_cluster would
  # otherwise exit before the later steps, leaking the IAM role and policy they own. A non-zero
  # status is still reported so the overall cleanup is not reported as successful.
  local rc=0
  cleanup_cluster || rc=$?
  cleanup_controller_iam_sa || rc=$?
  # Runs after cleanup_cluster so the OIDC provider trusting this role is already gone.
  cleanup_quic_cid_key_reader_iam || rc=$?
  return "${rc}"
}

#######################################
# Entry point
# Globals:
#   IMAGE_REPO_APP_MESH_CONTROLLER
#   IMAGE_TAG
# Arguments:
#   None
#
#######################################
main() {
  build_push_controller_image

  go install github.com/mikefarah/yq/v4@v4.6.1
  go install github.com/onsi/ginkgo/v2/ginkgo@v2.3.1
  trap "cleanup" EXIT
  setup_cluster
  setup_controller_iam_sa
  # Both no-op unless ENABLE_QUIC_CID_DELIVERY_TESTS=true. The driver install is independent of
  # the controller install order: the controller resolves the SecretProviderClass CRD through a
  # dynamic RESTMapper, so it picks up a late install without a restart.
  setup_secrets_store_csi_driver
  setup_quic_cid_key_reader_iam
  test_controller_image
}

# Only run the full pipeline when executed, not when sourced, so individual steps can be reused
# against an existing cluster:
#   source scripts/ci_e2e_test.sh
#   ENABLE_QUIC_CID_DELIVERY_TESTS=true CLUSTER_KUBECONFIG=$KUBECONFIG setup_secrets_store_csi_driver
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
