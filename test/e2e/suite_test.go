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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/oam-dev/cluster-gateway/credential-providers/api/v1alpha1"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/leader"
	"github.com/oam-dev/cluster-gateway/credential-providers/sdk/registration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/utils/ptr"
)

const (
	// namespace must match gateway.secretNamespace and the endpoint URI in values.yaml.
	namespace = "credential-provider-aws-e2e"
	release   = "credential-provider-aws"
	name      = "credential-provider-aws"
	chartDir  = "../../charts/credential-provider-aws"
	gatewaySA = "e2e-gateway"
	otherSA   = "e2e-other"
	grpcPort  = 8443
)

//go:embed fake-pod-identity.yaml
var fakePodIdentity []byte

var (
	ctx    = context.Background()
	kube   kubernetes.Interface
	conn   *grpc.ClientConn
	client v1alpha1.CredentialProviderClient
	stopPF chan struct{}
	cfg    *rest.Config
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	SetDefaultEventuallyTimeout(3 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)
	RunSpecs(t, "End-to-end Suite")
}

var _ = BeforeSuite(func() {
	var err error
	cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
	Expect(err).NotTo(HaveOccurred())
	kube, err = kubernetes.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred())

	_, err = kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	for _, sa := range []string{gatewaySA, otherSA} {
		_, err = kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: sa}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	By("deploying the fake Pod Identity endpoint")
	createManifest(fakePodIdentity)
	// The provider's first health check would fail without it and the next one is 30 seconds later.
	Eventually(deploymentReady("fake-pod-identity")).Should(BeTrue(), diagnostics)

	By("installing the chart")
	repository, tag := splitImage(os.Getenv("E2E_IMAGE"))
	helm("install", release, chartDir, "-n", namespace, "-f", "values.yaml",
		"--set", "image.repository="+repository, "--set", "image.tag="+tag)
	Eventually(deploymentReady(name)).Should(BeTrue(), diagnostics)
	Eventually(func() error {
		_, err := kube.CoreV1().Secrets(namespace).Get(ctx, registration.SecretName("aws"), metav1.GetOptions{})
		return err
	}).Should(Succeed(), diagnostics)

	By("port-forwarding to the leader")
	// Every pod serves the shared certificate, issued for the Service name, so the client verifies
	// it against that name and the registered CA, as cluster-gateway does through the Service.
	conn = dialPod(leaderPod())
	client = v1alpha1.NewCredentialProviderClient(conn)
})

var _ = AfterSuite(func() {
	if conn != nil {
		Expect(conn.Close()).To(Succeed())
	}
	if stopPF != nil {
		close(stopPF)
	}
	if kube == nil {
		return
	}
	// The release may be missing when BeforeSuite failed early; helm's output says so.
	out, err := exec.Command("helm", "uninstall", release, "-n", namespace, "--wait").CombinedOutput()
	GinkgoWriter.Printf("helm uninstall: %v\n%s\n", err, out)
	err = kube.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() bool {
		_, err := kube.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}).Should(BeTrue())
})

var _ = AfterEach(func() {
	if CurrentSpecReport().Failed() {
		GinkgoWriter.Print(diagnostics())
	}
})

func helm(args ...string) {
	GinkgoHelper()
	out, err := exec.Command("helm", args...).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "helm %s:\n%s", strings.Join(args, " "), out)
}

// splitImage splits E2E_IMAGE into repository and tag.
// shortcut: an image given by digest is not supported; add it when CI needs one.
func splitImage(image string) (string, string) {
	GinkgoHelper()
	if image == "" {
		image = "credential-provider-aws:e2e"
	}
	i := strings.LastIndex(image, ":")
	Expect(i).To(BeNumerically(">", strings.LastIndex(image, "/")), "E2E_IMAGE %q has no tag", image)
	return image[:i], image[i+1:]
}

var docSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// createManifest creates the ConfigMaps, Deployments and Services of a multi-document manifest in namespace.
func createManifest(manifest []byte) {
	GinkgoHelper()
	for _, doc := range docSeparator.Split(string(manifest), -1) {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode([]byte(doc), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		switch o := obj.(type) {
		case *corev1.ConfigMap:
			_, err = kube.CoreV1().ConfigMaps(namespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.Deployment:
			_, err = kube.AppsV1().Deployments(namespace).Create(ctx, o, metav1.CreateOptions{})
		case *corev1.Service:
			_, err = kube.CoreV1().Services(namespace).Create(ctx, o, metav1.CreateOptions{})
		default:
			Fail(fmt.Sprintf("unexpected object %T in the manifest", obj))
		}
		Expect(err).NotTo(HaveOccurred())
	}
}

func deploymentReady(deployment string) func() bool {
	return func() bool {
		d, err := kube.AppsV1().Deployments(namespace).Get(ctx, deployment, metav1.GetOptions{})
		return err == nil && d.Spec.Replicas != nil && *d.Spec.Replicas > 0 && d.Status.ReadyReplicas == *d.Spec.Replicas
	}
}

// serviceHost is the name cluster-gateway dials: the registration endpoint without the port.
var serviceHost = name + "." + namespace + ".svc"

// leaderPod returns the name of the pod that holds the provider's Lease.
func leaderPod() string {
	GinkgoHelper()
	lease, err := kube.CoordinationV1().Leases(namespace).Get(ctx, leader.LeaseName("aws"), metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
	return *lease.Spec.HolderIdentity
}

// providerPods returns the names of the provider's pods.
func providerPods() []string {
	GinkgoHelper()
	d, err := kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	Expect(err).NotTo(HaveOccurred())
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	Expect(err).NotTo(HaveOccurred())
	var names []string
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil {
			names = append(names, p.Name)
		}
	}
	return names
}

// dialPod port-forwards to pod and dials it over TLS, trusting the registered CA for serviceHost.
// The port-forward stops at the end of the suite.
func dialPod(pod string) *grpc.ClientConn {
	GinkgoHelper()
	local := portForward(cfg, pod)
	secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, registration.SecretName("aws"), metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	pool := x509.NewCertPool()
	Expect(pool.AppendCertsFromPEM(secret.Data[registration.KeyCA])).To(BeTrue(), "ca.crt holds no PEM certificate")
	c, err := grpc.NewClient(fmt.Sprintf("passthrough:///127.0.0.1:%d", local),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: serviceHost, MinVersion: tls.VersionTLS12})))
	Expect(err).NotTo(HaveOccurred())
	return c
}

// portForward forwards a free local port to the provider's gRPC port on pod and returns the local port.
// Like kubectl, it tries the WebSocket transport first and falls back to SPDY.
func portForward(cfg *rest.Config, pod string) uint16 {
	GinkgoHelper()
	url := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("portforward").URL()
	transport, upgrader, err := spdy.RoundTripperFor(cfg)
	Expect(err).NotTo(HaveOccurred())
	spdyDialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	wsDialer, err := portforward.NewSPDYOverWebsocketDialer(url, cfg)
	Expect(err).NotTo(HaveOccurred())
	dialer := portforward.NewFallbackDialer(wsDialer, spdyDialer, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})

	if stopPF == nil {
		stopPF = make(chan struct{}) // closed in AfterSuite, which stops every forward
	}
	ready := make(chan struct{})
	fw, err := portforward.New(dialer, []string{fmt.Sprintf("0:%d", grpcPort)}, stopPF, ready, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	errCh := make(chan error, 1)
	go func() { errCh <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-errCh:
		Fail(fmt.Sprintf("port-forward to %s: %v", pod, err))
	case <-time.After(time.Minute):
		Fail("port-forward to " + pod + " did not become ready")
	}
	ports, err := fw.GetPorts()
	Expect(err).NotTo(HaveOccurred())
	return ports[0].Local
}

// token mints a token for a ServiceAccount in namespace with the given audience.
func token(serviceAccount, audience string) string {
	GinkgoHelper()
	tr, err := kube.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, serviceAccount, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{Audiences: []string{audience}, ExpirationSeconds: ptr.To[int64](600)},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	return tr.Status.Token
}

// diagnostics returns the provider's logs and the namespace events, for failure messages.
func diagnostics() string {
	var b bytes.Buffer
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + name})
	if err != nil {
		fmt.Fprintf(&b, "list provider pods: %v\n", err)
	} else {
		for _, p := range pods.Items {
			logs, err := kube.CoreV1().Pods(namespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: "provider"}).DoRaw(ctx)
			fmt.Fprintf(&b, "--- logs of %s (err: %v)\n%s\n", p.Name, err, logs)
		}
	}
	events, err := kube.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		fmt.Fprintf(&b, "list events: %v\n", err)
		return b.String()
	}
	fmt.Fprintf(&b, "--- events in %s\n", namespace)
	for _, e := range events.Items {
		fmt.Fprintf(&b, "%s %s %s/%s %s: %s\n", e.LastTimestamp.Format(time.RFC3339), e.Type, e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason, e.Message)
	}
	return b.String()
}
