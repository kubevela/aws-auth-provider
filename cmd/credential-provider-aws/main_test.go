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

package main

import (
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"

	"github.com/kubevela/aws-auth-provider/internal/provider"
)

var _ = Describe("build", func() {
	var (
		env      map[string]string
		settings string
	)

	getenv := func(k string) string { return env[k] }

	writeSettings := func(content string) string {
		path := filepath.Join(GinkgoT().TempDir(), "settings.yaml")
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		return path
	}

	setPodIdentity := func() {
		env["AWS_CONTAINER_CREDENTIALS_FULL_URI"] = "http://127.0.0.1:1/v1/credentials"
		env["AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"] = filepath.Join(GinkgoT().TempDir(), "token")
	}
	setIRSA := func() {
		env["AWS_WEB_IDENTITY_TOKEN_FILE"] = filepath.Join(GinkgoT().TempDir(), "web-identity-token")
		env["AWS_ROLE_ARN"] = "arn:aws:iam::111111111111:role/provider"
		env["AWS_REGION"] = "us-east-1"
	}

	args := func(extra ...string) []string {
		return append([]string{
			"--config-file=" + settings,
			"--name=aws",
			"--allowed-caller=system:serviceaccount:vela-system:kubevela-cluster-gateway",
		}, extra...)
	}

	BeforeEach(func() {
		env = map[string]string{}
		settings = writeSettings("allowedRoles:\n- arn:aws:iam::222222222222:role/vela-{cluster}\n")
	})

	It("returns the provider and options for Pod Identity", func() {
		setPodIdentity()
		p, o, err := build(args(), getenv)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Name).To(Equal("aws"))
		Expect(o.AllowedCaller).To(Equal("system:serviceaccount:vela-system:kubevela-cluster-gateway"))
		Expect(o.ExtraRegistrationData).To(HaveKeyWithValue("identities", "podIdentity"))
		Expect(string(p.Schema())).To(Equal(provider.SchemaJSON))
	})

	It("defaults the name to aws", func() {
		setPodIdentity()
		_, o, err := build([]string{"--config-file=" + settings}, getenv)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Name).To(Equal("aws"))
	})

	It("lists both identities when both are in the environment", func() {
		setPodIdentity()
		setIRSA()
		_, o, err := build(args(), getenv)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.ExtraRegistrationData).To(HaveKeyWithValue("identities", "podIdentity,irsa"))
	})

	It("needs --config-file", func() {
		setPodIdentity()
		_, _, err := build([]string{"--name=aws"}, getenv)
		Expect(err).To(MatchError(ContainSubstring("--config-file")))
	})

	DescribeTable("refuses a default identity the pod does not have, naming the fix",
		func(setIdentity func(), defaultIdentity, want string) {
			setIdentity()
			settings = writeSettings("allowedRoles:\n- arn:aws:iam::222222222222:role/vela-{cluster}\n" + defaultIdentity)
			_, _, err := build(args(), getenv)
			Expect(err).To(MatchError(want))
		},
		Entry("irsa set, only Pod Identity in the pod", setPodIdentity, "defaultIdentity: irsa\n",
			"defaultIdentity irsa is not available in this pod (available: podIdentity): "+
				"set irsa.roleArn in the chart (env AWS_ROLE_ARN and AWS_WEB_IDENTITY_TOKEN_FILE), or set defaultIdentity to podIdentity"),
		Entry("empty, so podIdentity, with only IRSA in the pod", setIRSA, "",
			"defaultIdentity podIdentity is not available in this pod (available: irsa): "+
				"an empty defaultIdentity means podIdentity; create an EKS Pod Identity association for the ServiceAccount, or set defaultIdentity to irsa"),
	)

	It("returns the error from provider.Identities when no identity is in the environment", func() {
		_, wantErr := provider.Identities(getenv)
		Expect(wantErr).To(HaveOccurred())
		_, _, err := build(args(), getenv)
		Expect(err).To(MatchError(wantErr.Error()))
	})

	It("leaves the advertise address to the SDK default, the Service", func() {
		setPodIdentity()
		_, o, err := build(args(), getenv)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.AdvertiseAddress).To(BeEmpty())
	})

	It("refuses the removed --advertise-pod-ip flag", func() {
		setPodIdentity()
		_, _, err := build(args("--advertise-pod-ip"), getenv)
		Expect(err).To(MatchError(ContainSubstring("advertise-pod-ip")))
	})

	It("returns only the usage for --help", func() {
		_, _, err := build([]string{"--help"}, getenv)
		Expect(errors.Is(err, pflag.ErrHelp)).To(BeTrue())
		Expect(err.Error()).To(HavePrefix("      --advertise-address"))
		Expect(err.Error()).To(ContainSubstring("--config-file"))
		Expect(err.Error()).NotTo(ContainSubstring("help requested"))
	})

	It("refuses a stray positional argument, naming the first one", func() {
		setPodIdentity()
		_, _, err := build(args("extra", "more"), getenv)
		Expect(err).To(MatchError(`unexpected argument "extra"`))
	})

	It("refuses an unknown flag", func() {
		setPodIdentity()
		_, _, err := build(args("--no-such-flag"), getenv)
		Expect(err).To(MatchError(ContainSubstring("no-such-flag")))
	})
})
