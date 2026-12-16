/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/elbv2"
)

// +kubebuilder:validation:Enum=instance;ip
// TargetType is the targetType of your ELBV2 TargetGroup.
//
// * with `instance` TargetType, nodes with nodePort for your service will be registered as targets
// * with `ip` TargetType, Pods with containerPort for your service will be registered as targets
type TargetType string

const (
	TargetTypeInstance TargetType = "instance"
	TargetTypeIP       TargetType = "ip"
)

// +kubebuilder:validation:Enum=ipv4;ipv6
// TargetGroupIPAddressType is the IP Address type of your ELBV2 TargetGroup.
type TargetGroupIPAddressType string

const (
	TargetGroupIPAddressTypeIPv4 TargetGroupIPAddressType = "ipv4"
	TargetGroupIPAddressTypeIPv6 TargetGroupIPAddressType = "ipv6"
)

// ServiceReference defines reference to a Kubernetes Service and its ServicePort.
type ServiceReference struct {
	// Name is the name of the Service.
	Name string `json:"name"`

	// Port is the port of the ServicePort.
	Port intstr.IntOrString `json:"port"`
}

// IPBlock defines source/destination IPBlock in networking rules.
type IPBlock struct {
	// CIDR is the network CIDR.
	// Both IPV4 or IPV6 CIDR are accepted.
	CIDR string `json:"cidr"`
}

// SecurityGroup defines reference to an AWS EC2 SecurityGroup.
type SecurityGroup struct {
	// GroupID is the EC2 SecurityGroupID.
	GroupID string `json:"groupID"`
}

// NetworkingPeer defines the source/destination peer for networking rules.
type NetworkingPeer struct {
	// IPBlock defines an IPBlock peer.
	// If specified, none of the other fields can be set.
	// +optional
	IPBlock *IPBlock `json:"ipBlock,omitempty"`

	// SecurityGroup defines a SecurityGroup peer.
	// If specified, none of the other fields can be set.
	// +optional
	SecurityGroup *SecurityGroup `json:"securityGroup,omitempty"`
}

// +kubebuilder:validation:Enum=TCP;UDP
// NetworkingProtocol defines the protocol for networking rules.
type NetworkingProtocol string

const (
	// NetworkingProtocolTCP is the TCP protocol.
	NetworkingProtocolTCP NetworkingProtocol = "TCP"

	// NetworkingProtocolUDP is the UDP protocol.
	NetworkingProtocolUDP NetworkingProtocol = "UDP"
)

// NetworkingPort defines the port and protocol for networking rules.
type NetworkingPort struct {
	// The protocol which traffic must match.
	// If protocol is unspecified, it defaults to TCP.
	Protocol *NetworkingProtocol `json:"protocol,omitempty"`

	// The port which traffic must match.
	// When NodePort endpoints(instance TargetType) is used, this must be a numerical port.
	// When Port endpoints(ip TargetType) is used, this can be either numerical or named port on pods.
	// if port is unspecified, it defaults to all ports.
	// +optional
	Port *intstr.IntOrString `json:"port,omitempty"`
}

// NetworkingIngressRule defines a particular set of traffic that is allowed to access TargetGroup's targets.
type NetworkingIngressRule struct {
	// List of peers which should be able to access the targets in TargetGroup.
	// At least one NetworkingPeer should be specified.
	From []NetworkingPeer `json:"from"`

	// List of ports which should be made accessible on the targets in TargetGroup.
	// If ports is empty or unspecified, it defaults to all ports with TCP.
	Ports []NetworkingPort `json:"ports"`
}

// TargetGroupBindingNetworking defines the networking rules to allow ELBV2 LoadBalancer to access targets in TargetGroup.
type TargetGroupBindingNetworking struct {
	// List of ingress rules to allow ELBV2 LoadBalancer to access targets in TargetGroup.
	// +optional
	Ingress []NetworkingIngressRule `json:"ingress,omitempty"`
}

// QuicCidEncryptionKeyDeliveryMode selects who delivers the QUIC CID encryption key to targets.
// +kubebuilder:validation:Enum=LBCManaged;CustomerManaged
type QuicCidEncryptionKeyDeliveryMode string

const (
	// QuicCidEncryptionKeyDeliveryModeLBCManaged has the controller deliver the key to target pods.
	QuicCidEncryptionKeyDeliveryModeLBCManaged QuicCidEncryptionKeyDeliveryMode = "LBCManaged"
	// QuicCidEncryptionKeyDeliveryModeCustomerManaged surfaces the secret ARN and leaves delivery to the customer.
	QuicCidEncryptionKeyDeliveryModeCustomerManaged QuicCidEncryptionKeyDeliveryMode = "CustomerManaged"
)

// QuicCidEncryptionKeyDelivery configures how the NLB-managed QUIC CID encryption key is delivered to targets.
type QuicCidEncryptionKeyDelivery struct {
	// mode selects who delivers the key. Defaults to LBCManaged when omitted.
	// +optional
	// +kubebuilder:default=LBCManaged
	Mode QuicCidEncryptionKeyDeliveryMode `json:"mode,omitempty"`
}

// TargetGroupBindingSpec defines the desired state of TargetGroupBinding
type TargetGroupBindingSpec struct {
	// targetGroupARN is the Amazon Resource Name (ARN) for the TargetGroup.
	// +optional
	TargetGroupARN string `json:"targetGroupARN,omitempty"`

	// targetGroupName is the Name of the TargetGroup.
	// +optional
	TargetGroupName string `json:"targetGroupName,omitempty"`

	// MultiClusterTargetGroup Denotes if the TargetGroup is shared among multiple clusters
	// +optional
	MultiClusterTargetGroup bool `json:"multiClusterTargetGroup,omitempty"`

	// targetType is the TargetType of TargetGroup. If unspecified, it will be automatically inferred.
	// +optional
	TargetType *TargetType `json:"targetType,omitempty"`

	// targetGroupProtocol is the Protocol of the TargetGroup. If unspecified, it will be automatically inferred.
	// +optional
	// +kubebuilder:validation:Enum=HTTP;HTTPS;TCP;TLS;UDP;TCP_UDP;QUIC;TCP_QUIC;GENEVE
	TargetGroupProtocol *elbv2.Protocol `json:"targetGroupProtocol,omitempty"`

	// quicCidEncryptionKeyDelivery configures how the QUIC CID encryption key is delivered to the
	// target pods. It applies only to QUIC/TCP_QUIC target groups with encryption enabled. If
	// omitted, key delivery defaults to LBCManaged with pod mount auto-injection. For LBC-managed
	// TargetGroupBindings this is populated from the Service annotation or Gateway
	// TargetGroupConfiguration; for a TargetGroupBinding you create yourself against an externally
	// managed target group, set it directly here.
	// +optional
	QuicCidEncryptionKeyDelivery *QuicCidEncryptionKeyDelivery `json:"quicCidEncryptionKeyDelivery,omitempty"`

	// serviceRef is a reference to a Kubernetes Service and ServicePort.
	ServiceRef ServiceReference `json:"serviceRef"`

	// networking defines the networking rules to allow ELBV2 LoadBalancer to access targets in TargetGroup.
	// +optional
	Networking *TargetGroupBindingNetworking `json:"networking,omitempty"`

	// node selector for instance type target groups to only register certain nodes
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// ipAddressType specifies whether the target group is of type IPv4 or IPv6. If unspecified, it will be automatically inferred.
	// +optional
	IPAddressType *TargetGroupIPAddressType `json:"ipAddressType,omitempty"`

	// VpcID is the VPC of the TargetGroup. If unspecified, it will be automatically inferred.
	// +optional
	VpcID string `json:"vpcID,omitempty"`

	// IAM Role ARN to assume when calling AWS APIs. Useful if the target group is in a different AWS account
	// +optional
	IamRoleArnToAssume string `json:"iamRoleArnToAssume,omitempty"`

	// IAM Role ARN to assume when calling AWS APIs. Needed to assume a role in another account and prevent the confused deputy problem. https://docs.aws.amazon.com/IAM/latest/UserGuide/confused-deputy.html
	// +optional
	AssumeRoleExternalId string `json:"assumeRoleExternalId,omitempty"`

	// registerTargetsWithPodAvailabilityZone specifies whether cross-account targets are registered with the
	// availability zone of the pod's node instead of "all". Requires iamRoleArnToAssume. Enables in-AZ routing
	// when cross-zone load balancing is disabled. Availability zone names are translated across accounts using
	// availability zone IDs, so the assumed role requires ec2:DescribeAvailabilityZones.
	// +optional
	RegisterTargetsWithPodAvailabilityZone *bool `json:"registerTargetsWithPodAvailabilityZone,omitempty"`
}

// TargetGroupBindingStatus defines the observed state of TargetGroupBinding
type TargetGroupBindingStatus struct {
	// The generation observed by the TargetGroupBinding controller.
	// +optional
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the current conditions of the TargetGroupBinding.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// QuicCidEncryption reflects the QUIC CID encryption state of the target group.
	// The presence of secretArn indicates QUIC CID encryption is enabled.
	// +optional
	QuicCidEncryption *TargetGroupBindingQuicCidEncryption `json:"quicCidEncryption,omitempty"`
}

// TargetGroupBindingQuicCidEncryption contains the QUIC CID encryption status of the target group.
type TargetGroupBindingQuicCidEncryption struct {
	// SecretArn is the ARN of the NLB-managed Secrets Manager secret holding the QUIC CID
	// encryption key. Its presence indicates QUIC CID encryption is enabled on the target group.
	// +optional
	SecretArn string `json:"secretArn,omitempty"`

	// SecretStatus reflects the health of the QUIC CID encryption secret as reported by the load
	// balancer. The secret is active when it is accessible and QUIC CID encryption is operating
	// normally, and impaired when the load balancer cannot use the secret and QUIC CID encryption
	// is degraded.
	// +optional
	SecretStatus string `json:"secretStatus,omitempty"`

	// Reason describes why the QUIC CID encryption secret is impaired. It is populated only when the
	// secret status is impaired and identifies the underlying cause so the condition can be
	// diagnosed and resolved.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="SERVICE-NAME",type="string",JSONPath=".spec.serviceRef.name",description="The Kubernetes Service's name"
// +kubebuilder:printcolumn:name="SERVICE-PORT",type="string",JSONPath=".spec.serviceRef.port",description="The Kubernetes Service's port"
// +kubebuilder:printcolumn:name="TARGET-TYPE",type="string",JSONPath=".spec.targetType",description="The AWS TargetGroup's TargetType"
// +kubebuilder:printcolumn:name="ARN",type="string",JSONPath=".spec.targetGroupARN",description="The AWS TargetGroup's Amazon Resource Name",priority=1
// +kubebuilder:printcolumn:name="NAME",type="string",JSONPath=".spec.targetGroupName",description="The AWS TargetGroup's Name",priority=2
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// TargetGroupBinding is the Schema for the TargetGroupBinding API
type TargetGroupBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TargetGroupBindingSpec   `json:"spec,omitempty"`
	Status TargetGroupBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TargetGroupBindingList contains a list of TargetGroupBinding
type TargetGroupBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TargetGroupBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(&TargetGroupBinding{}, &TargetGroupBindingList{})
}
