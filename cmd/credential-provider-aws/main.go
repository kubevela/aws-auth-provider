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

// Command credential-provider-aws serves EKS credentials to cluster-gateway.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/oam-dev/cluster-gateway/credential-providers/sdk"
	"github.com/spf13/pflag"
	"k8s.io/utils/clock"

	"github.com/kubevela/aws-auth-provider/internal/provider"
)

func main() {
	p, o, err := build(os.Args[1:], os.Getenv)
	if errors.Is(err, pflag.ErrHelp) {
		fmt.Print(err)
		return
	}
	if err != nil {
		slog.Error("credential-provider-aws cannot start", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = sdk.Run(ctx, p, o)
	stop()
	if err != nil {
		slog.Error("credential-provider-aws stopped", "error", err)
		os.Exit(1)
	}
}

// build parses the flags, loads the settings and the identities, and returns what main passes to sdk.Run.
func build(args []string, getenv func(string) string) (sdk.Provider, sdk.Options, error) {
	o := sdk.Options{Name: "aws"}
	var configFile string
	fs := pflag.NewFlagSet("credential-provider-aws", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&configFile, "config-file", "", "path of the settings file (allowedRoles, defaultIdentity)")
	sdk.BindFlags(fs, &o)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return nil, sdk.Options{}, usage(fs.FlagUsages())
		}
		return nil, sdk.Options{}, err
	}
	if fs.NArg() > 0 {
		return nil, sdk.Options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if configFile == "" {
		return nil, sdk.Options{}, errors.New("--config-file is required")
	}
	settings, err := provider.LoadSettings(configFile)
	if err != nil {
		return nil, sdk.Options{}, err
	}
	identities, err := provider.Identities(getenv)
	if err != nil {
		return nil, sdk.Options{}, err
	}
	names := provider.IdentityNames(identities)
	if _, ok := identities[settings.DefaultIdentity]; !ok {
		return nil, sdk.Options{}, fmt.Errorf("defaultIdentity %s is not available in this pod (available: %s): %s", settings.DefaultIdentity, strings.Join(names, ","), defaultIdentityHint[settings.DefaultIdentity])
	}
	o.ExtraRegistrationData = map[string]string{"identities": strings.Join(names, ",")}
	return provider.New(settings, identities, provider.NewClients(), clock.RealClock{}), o, nil
}

// defaultIdentityHint tells the operator how to fix a default identity the pod does not have.
var defaultIdentityHint = map[string]string{
	provider.IdentityPodIdentity: "an empty defaultIdentity means podIdentity; create an EKS Pod Identity association for the ServiceAccount, or set defaultIdentity to irsa",
	provider.IdentityIRSA:        "set irsa.roleArn in the chart (env AWS_ROLE_ARN and AWS_WEB_IDENTITY_TOKEN_FILE), or set defaultIdentity to podIdentity",
}

// usage is the error build returns for --help: its text is the flag usage only, and it is pflag.ErrHelp.
type usage string

func (u usage) Error() string      { return string(u) }
func (usage) Is(target error) bool { return target == pflag.ErrHelp }
