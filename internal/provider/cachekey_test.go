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

package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/auth"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"
)

// Requirement 14.15: the SDK keys its credential and description caches on the cluster and the
// SHA-256 of the config bytes, before the provider sees the request. The provider resolves the
// identity from those bytes and from defaultIdentity, which it reads once at start. So within one
// process, one key always resolves to one identity, and a new default needs a new process, whose
// caches start empty. These specs run the provider behind sdk.Run and check that through the
// hub access key that made each AssumeRole call.
var _ = Describe("cache key and identity", func() {
	const (
		cachePodKey  = "AKIDPOD"
		cacheIRSAKey = "AKIDIRSA"
		cacheCluster = "spoke-a"
		cacheCaller  = "system:serviceaccount:vela-system:kubevela-cluster-gateway"
		cacheHost    = "provider.test"
		cacheNS      = "vela-system"
	)
	configFor := func(identity string) []byte {
		extra := ""
		if identity != "" {
			extra = `,"identity":"` + identity + `"`
		}
		return []byte(`{"clusterName":"eks-spoke-a","externalId":"ext","region":"us-west-2","roleArn":"arn:aws:iam::222222222222:role/vela-spoke-a"` + extra + `}`)
	}

	var (
		cloud  *fakeAWS
		client *fake.Clientset
	)

	// serveAs runs one provider replica, the pod named pod, with the given default identity behind
	// sdk.Run until stop is called. It returns a CredentialProvider client that trusts the registered CA.
	serveAs := func(defaultIdentity, pod string) (v1alpha1.CredentialProviderClient, func()) {
		GinkgoHelper()
		p := New(Settings{AllowedRoles: []string{"arn:aws:iam::222222222222:role/vela-{cluster}"}, DefaultIdentity: defaultIdentity},
			map[string]aws.CredentialsProvider{
				IdentityPodIdentity: staticCreds(cachePodKey, "pod-fake-secret", "pod-fake-session"),
				IdentityIRSA:        staticCreds(cacheIRSAKey, "irsa-fake-secret", "irsa-fake-session"),
			}, cloud, clock.RealClock{})
		lis, healthLis := bufconn.Listen(1<<20), bufconn.Listen(1<<20)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- sdk.Run(ctx, p, sdk.Options{
				Name: "aws", Namespace: cacheNS, AllowedCaller: cacheCaller, DeploymentName: "credential-provider-aws",
				AdvertiseAddress: cacheHost + ":8443", Identity: pod,
				LeaseDuration: time.Second, RenewDeadline: 400 * time.Millisecond, RetryPeriod: 100 * time.Millisecond,
				HealthCheckInterval: time.Minute, KubeClient: client, Listener: lis, HealthListener: healthLis,
				Logger: slog.New(slog.DiscardHandler), ShutdownDelay: time.Millisecond,
			})
		}()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		}
		DeferCleanup(stop)

		dial := func(l *bufconn.Listener, creds credentials.TransportCredentials) *grpc.ClientConn {
			conn, err := grpc.NewClient("passthrough:///bufnet",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }),
				grpc.WithTransportCredentials(creds))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(conn.Close)
			return conn
		}
		health := healthpb.NewHealthClient(dial(healthLis, insecure.NewCredentials()))
		Eventually(func() healthpb.HealthCheckResponse_ServingStatus {
			resp, err := health.Check(context.Background(), &healthpb.HealthCheckRequest{})
			if err != nil {
				return healthpb.HealthCheckResponse_UNKNOWN
			}
			return resp.GetStatus()
		}, 5*time.Second).Should(Equal(healthpb.HealthCheckResponse_SERVING))

		// SERVING does not wait for the registration Secret: the leader writes it on its own.
		var s *corev1.Secret
		Eventually(func() error {
			var err error
			s, err = client.CoreV1().Secrets(cacheNS).Get(context.Background(), registration.SecretName("aws"), metav1.GetOptions{})
			return err
		}, 5*time.Second).Should(Succeed())
		pool := x509.NewCertPool()
		Expect(pool.AppendCertsFromPEM(s.Data[registration.KeyCA])).To(BeTrue())
		conn := dial(lis, credentials.NewTLS(&tls.Config{ServerName: cacheHost, RootCAs: pool, MinVersion: tls.VersionTLS12}))
		return v1alpha1.NewCredentialProviderClient(conn), stop
	}

	serve := func(defaultIdentity string) (v1alpha1.CredentialProviderClient, func()) {
		GinkgoHelper()
		return serveAs(defaultIdentity, "pod-a")
	}

	callCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer good"), 5*time.Second)
	}
	getToken := func(c v1alpha1.CredentialProviderClient, config []byte) string {
		GinkgoHelper()
		ctx, cancel := callCtx()
		defer cancel()
		cred, err := c.GetCredential(ctx, &v1alpha1.CredentialRequest{Cluster: cacheCluster, ConfigJson: config, Endpoint: "https://eks-spoke-a.example.invalid"})
		Expect(err).NotTo(HaveOccurred())
		return cred.GetToken()
	}
	describe := func(c v1alpha1.CredentialProviderClient, config []byte) {
		GinkgoHelper()
		ctx, cancel := callCtx()
		defer cancel()
		_, err := c.DescribeCluster(ctx, &v1alpha1.DescribeClusterRequest{Cluster: cacheCluster, ConfigJson: config})
		Expect(err).NotTo(HaveOccurred())
	}
	// hubKeys lists, in order, the hub access key of every AssumeRole call so far.
	hubKeys := func() []string {
		var keys []string
		for _, call := range cloud.Calls() {
			keys = append(keys, call.CallerKey)
		}
		return keys
	}

	BeforeEach(func() {
		cloud = &fakeAWS{Cluster: eksCluster(types.ClusterStatusActive)}
		client = fake.NewClientset(&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "credential-provider-aws", Namespace: cacheNS, UID: "deployment-uid"},
		})
		client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			out := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
			if out.Spec.Token == "good" {
				out.Status = authnv1.TokenReviewStatus{
					Authenticated: true,
					User:          authnv1.UserInfo{Username: cacheCaller},
					Audiences:     []string{auth.Audience("aws")},
				}
			}
			return true, out, nil
		})
	})

	It("keeps explicit irsa and the default podIdentity in different credential entries", func() {
		c, _ := serve(IdentityPodIdentity)
		byDefault := getToken(c, configFor(""))
		byIRSA := getToken(c, configFor(IdentityIRSA))
		Expect(byIRSA).NotTo(Equal(byDefault))
		Expect(hubKeys()).To(Equal([]string{cachePodKey, cacheIRSAKey}))

		// Each config is now served from its own entry, made with its own identity.
		Expect(getToken(c, configFor(""))).To(Equal(byDefault))
		Expect(getToken(c, configFor(IdentityIRSA))).To(Equal(byIRSA))
		Expect(hubKeys()).To(HaveLen(2))
	})

	It("keeps explicit podIdentity and the default podIdentity apart, both made with Pod Identity", func() {
		c, _ := serve(IdentityPodIdentity)
		byDefault := getToken(c, configFor(""))
		explicit := getToken(c, configFor(IdentityPodIdentity))
		Expect(explicit).NotTo(Equal(byDefault))
		Expect(hubKeys()).To(Equal([]string{cachePodKey, cachePodKey}))
		Expect(getToken(c, configFor(""))).To(Equal(byDefault))
		Expect(getToken(c, configFor(IdentityPodIdentity))).To(Equal(explicit))
		Expect(hubKeys()).To(HaveLen(2))
	})

	It("keeps explicit irsa and the default podIdentity in different description entries", func() {
		c, _ := serve(IdentityPodIdentity)
		describe(c, configFor(""))
		describe(c, configFor(IdentityIRSA))
		Expect(hubKeys()).To(Equal([]string{cachePodKey, cacheIRSAKey}))
	})

	It("resolves the same identity on every replica: each replica keeps its own entries, made with that identity", func() {
		a, _ := serveAs(IdentityPodIdentity, "pod-a")
		b, _ := serveAs(IdentityPodIdentity, "pod-b") // a standby that serves too
		getToken(a, configFor(""))
		getToken(b, configFor(""))
		getToken(b, configFor(IdentityIRSA))
		Expect(hubKeys()).To(Equal([]string{cachePodKey, cachePodKey, cacheIRSAKey}),
			"the default resolves to Pod Identity on both replicas; explicit irsa uses IRSA")
		// Each replica now answers from its own cache, with no new AssumeRole.
		getToken(a, configFor(""))
		getToken(b, configFor(""))
		getToken(b, configFor(IdentityIRSA))
		Expect(hubKeys()).To(HaveLen(3))
	})

	It("serves no entry made under the old default after the default identity changes", func() {
		c, stop := serve(IdentityPodIdentity)
		old := getToken(c, configFor(""))
		Expect(hubKeys()).To(Equal([]string{cachePodKey}))
		stop()

		// defaultIdentity is read once at start, so a new default means a new process.
		c, _ = serve(IdentityIRSA)
		Expect(getToken(c, configFor(""))).NotTo(Equal(old))
		Expect(hubKeys()).To(Equal([]string{cachePodKey, cacheIRSAKey}))
	})
})
