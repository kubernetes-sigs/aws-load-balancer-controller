#!/usr/bin/env bash

#######################################
# Create IAM policy
#
# Globals:
#   None
# Arguments:
#   policy_name     name of IAM policy
#   policy_file     file of IAM policy
#   region          aws region
#
# sample: iam::create_policy awesome-repo path/to/awesome-repo.json us-west-2
iam::create_policy() {
  declare -r policy_name="$1" policy_file="$2" region="$3"
  aws iam create-policy \
    --region "${region}" \
    --policy-name "${policy_name}" \
    --policy-document "file://${policy_file}" \
    --query 'Policy.Arn' --output text 2>/dev/null
}

#######################################
# Delete IAM policy
#
# Globals:
#   None
# Arguments:
#   policy_arn      arn of IAM policy
#   region          aws region
#
# sample: iam::delete_policy arn:aws:iam::xxxxx:policy/xxxxxx
iam::delete_policy() {
  declare -r policy_arn="$1" region="$2"

  aws iam delete-policy \
    --region "${region}" \
    --policy-arn "${policy_arn}"
}
#######################################
# Create IAM role with a caller-supplied trust policy
#
# Used where eksctl::create_iamserviceaccount cannot be: it binds a role to one concrete
# namespace/ServiceAccount pair, so it cannot express a trust condition covering the randomly
# generated namespaces the e2e framework allocates at run time.
#
# Globals:
#   None
# Arguments:
#   role_name          name of IAM role
#   trust_policy_file  file holding the assume-role trust policy document
#   region             aws region
#
# sample: iam::create_role awesome-role path/to/trust.json us-west-2
iam::create_role() {
  declare -r role_name="$1" trust_policy_file="$2" region="$3"
  aws iam create-role \
    --region "${region}" \
    --role-name "${role_name}" \
    --assume-role-policy-document "file://${trust_policy_file}" \
    --query 'Role.Arn' --output text 2>/dev/null
}

#######################################
# Attach IAM policy to IAM role
#
# Globals:
#   None
# Arguments:
#   role_name    name of IAM role
#   policy_arn   arn of IAM policy
#   region       aws region
iam::attach_role_policy() {
  declare -r role_name="$1" policy_arn="$2" region="$3"

  aws iam attach-role-policy \
    --region "${region}" \
    --role-name "${role_name}" \
    --policy-arn "${policy_arn}"
}

#######################################
# Detach IAM policy from IAM role
#
# Globals:
#   None
# Arguments:
#   role_name    name of IAM role
#   policy_arn   arn of IAM policy
#   region       aws region
iam::detach_role_policy() {
  declare -r role_name="$1" policy_arn="$2" region="$3"

  aws iam detach-role-policy \
    --region "${region}" \
    --role-name "${role_name}" \
    --policy-arn "${policy_arn}"
}

#######################################
# Delete IAM role
#
# All attached managed policies must be detached first, or the delete is rejected.
#
# Globals:
#   None
# Arguments:
#   role_name    name of IAM role
#   region       aws region
iam::delete_role() {
  declare -r role_name="$1" region="$2"

  aws iam delete-role \
    --region "${region}" \
    --role-name "${role_name}"
}
