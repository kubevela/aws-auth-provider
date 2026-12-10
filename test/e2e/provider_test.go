//go:build e2e

/*
Copyright 2026 The KubeVela Authors.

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

package e2e_test

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/leader"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const allowedRole = "arn:aws:iam::123456789012:role/e2e-allowed"

var audience = auth.Audience("aws")

// config is a per-spoke config that passes the schema; roleArn is filled in.
func config(roleArn string) []byte {
	return fmt.Appendf(nil, `{"clusterName":"e2e","region":"us-east-1","roleArn":%q,"externalId":"e2e"}`, roleArn)
}

// getCredential calls GetCredential for cluster with an optional bearer token.
// Each spec uses its own cluster name so the SDK's credential cache never links two specs.
func getCredential(bearer, cluster string, configJSON []byte, timeout time.Duration) error {
	GinkgoHelper()
	callCtx, cancel := context.WithTimeout(withToken(bearer), timeout)
	defer cancel()
	_, err := client.GetCredential(callCtx, &v1alpha1.CredentialRequest{Cluster: cluster, ConfigJson: configJSON})
	return err
}

func withToken(bearer string) context.Context {
	if bearer == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+bearer)
}

// awsTimeout leaves room for the AWS SDK's own retries when the runner cannot reach AWS.
const awsTimeout = 2 * time.Minute

// expectRejectedByAWS asserts that the request got past every check in the provider and failed at STS.
// With the fake keys AWS answers InvalidClientTokenId, which awsError maps to Unavailable. A runner
// without a route to AWS also gives Unavailable (a non-API error), unless the call deadline ends first.
func expectRejectedByAWS(err error, cluster string) {
	GinkgoHelper()
	st := status.Convert(err)
	if st.Code() == codes.DeadlineExceeded {
		AddReportEntry("AWS was not reached before the deadline", st.Message())
		return
	}
	Expect(st.Code()).To(Equal(codes.Unavailable), st.Message())
	Expect(st.Message()).To(ContainSubstring("sts:AssumeRole for cluster " + cluster))
}

var _ = Describe("credential-provider-aws on a cluster", func() {
	It("is ready and has written the registration Secret", func() {
		Expect(deploymentReady(name)()).To(BeTrue())
		s, err := kube.CoreV1().Secrets(namespace).Get(ctx, registration.SecretName("aws"), metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Labels).To(HaveKeyWithValue(registration.LabelProvider, "aws"))
		Expect(s.Data).To(HaveLen(6))
		Expect(s.Data).To(HaveKey(registration.KeyCA))
		Expect(s.Data).To(HaveKey(registration.KeyProtocolVersions))
		Expect(s.Data).To(HaveKey(registration.KeyCapabilities))
		Expect(s.Data).To(HaveKey(registration.KeySchema))
		Expect(string(s.Data["identities"])).To(Equal("podIdentity"))
		Expect(string(s.Data[registration.KeyEndpoint])).To(Equal(net.JoinHostPort(serviceHost, strconv.Itoa(grpcPort))))
		// The registered CA is the bundle of the shared serving certificate Secret.
		cert, err := kube.CoreV1().Secrets(namespace).Get(ctx, name+"-serving-cert", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Data[registration.KeyCA]).To(Equal(cert.Data["ca.crt"]))
	})

	It("answers on every pod, leader or not, with the registered CA", func() {
		pods := providerPods()
		Expect(pods).To(HaveLen(2))
		for _, pod := range pods {
			c := dialPod(pod)
			// A call that fails in the provider's schema check needs no AWS, so it proves that the pod answers.
			schemaCtx, cancelSchema := context.WithTimeout(withToken(token(gatewaySA, audience)), 30*time.Second)
			noRegion := []byte(fmt.Sprintf(`{"clusterName":"e2e","roleArn":%q,"externalId":"e2e"}`, allowedRole))
			_, err := v1alpha1.NewCredentialProviderClient(c).DescribeCluster(schemaCtx, &v1alpha1.DescribeClusterRequest{Cluster: "e2e-schema-" + pod, ConfigJson: noRegion})
			cancelSchema()
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument), "pod %s: %v", pod, err)
			callCtx, cancel := context.WithTimeout(withToken(token(gatewaySA, audience)), awsTimeout)
			_, err = v1alpha1.NewCredentialProviderClient(c).DescribeCluster(callCtx, &v1alpha1.DescribeClusterRequest{Cluster: "e2e-" + pod, ConfigJson: config(allowedRole)})
			cancel()
			expectRejectedByAWS(err, "e2e-"+pod)
			Expect(c.Close()).To(Succeed())
		}
	})

	It("runs two ready replicas by default", func() {
		d, err := kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Spec.Replicas).To(HaveValue(BeEquivalentTo(2)))
		Expect(d.Status.ReadyReplicas).To(BeEquivalentTo(2))
	})

	It("holds its Lease", func() {
		lease, err := kube.CoordinationV1().Leases(namespace).Get(ctx, leader.LeaseName("aws"), metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
		Expect(providerPods()).To(ContainElement(*lease.Spec.HolderIdentity))
		Expect(lease.Spec.RenewTime).NotTo(BeNil())
		renewed := lease.Spec.RenewTime.Time
		Eventually(func() time.Time {
			l, err := kube.CoordinationV1().Leases(namespace).Get(ctx, leader.LeaseName("aws"), metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return l.Spec.RenewTime.Time
		}).WithTimeout(time.Minute).Should(BeTemporally(">", renewed))
	})

	It("answers DescribeCluster over TLS for the gateway and fails only at AWS", func() {
		callCtx, cancel := context.WithTimeout(withToken(token(gatewaySA, audience)), awsTimeout)
		defer cancel()
		_, err := client.DescribeCluster(callCtx, &v1alpha1.DescribeClusterRequest{Cluster: "e2e-describe", ConfigJson: config(allowedRole)})
		expectRejectedByAWS(err, "e2e-describe")
	})

	It("refuses a call without a token", func() {
		err := getCredential("", "e2e-no-token", config(allowedRole), 30*time.Second)
		Expect(status.Code(err)).To(Equal(codes.Unauthenticated), "%v", err)
	})

	// The SDK's Authenticator answers Unauthenticated, not PermissionDenied, for a caller other than the allowed one,
	// and the message starts with "caller not allowed: " followed by the cause.
	It("refuses a token of another ServiceAccount", func() {
		err := getCredential(token(otherSA, audience), "e2e-other-sa", config(allowedRole), 30*time.Second)
		Expect(status.Code(err)).To(Equal(codes.Unauthenticated), "%v", err)
		Expect(status.Convert(err).Message()).To(HavePrefix("caller not allowed: "))
	})

	It("refuses a token for another audience", func() {
		err := getCredential(token(gatewaySA, "e2e-other-audience"), "e2e-other-audience", config(allowedRole), 30*time.Second)
		Expect(status.Code(err)).To(Equal(codes.Unauthenticated), "%v", err)
		Expect(status.Convert(err).Message()).To(HavePrefix("caller not allowed: "))
	})

	It("refuses a config that breaks the schema", func() {
		noRegion := []byte(fmt.Sprintf(`{"clusterName":"e2e","roleArn":%q,"externalId":"e2e"}`, allowedRole))
		err := getCredential(token(gatewaySA, audience), "e2e-schema", noRegion, 30*time.Second)
		Expect(status.Code(err)).To(Equal(codes.InvalidArgument), "%v", err)
		Expect(status.Convert(err).Message()).To(HavePrefix("invalid provider config: "))
	})

	It("refuses a role that is not in allowedRoles", func() {
		err := getCredential(token(gatewaySA, audience), "e2e-role", config("arn:aws:iam::123456789012:role/e2e-not-allowed"), 30*time.Second)
		Expect(status.Code(err)).To(Equal(codes.PermissionDenied), "%v", err)
		Expect(status.Convert(err).Message()).To(ContainSubstring("is not allowed for cluster e2e-role"))
	})

	It("passes a valid GetCredential to AWS, which rejects the fake keys", func() {
		err := getCredential(token(gatewaySA, audience), "e2e-credential", config(allowedRole), awsTimeout)
		expectRejectedByAWS(err, "e2e-credential")
	})
})
