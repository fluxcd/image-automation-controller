/*
Copyright 2020 The Flux authors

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
	"crypto/tls"
	"fmt"
	"os"

	flag "github.com/spf13/pflag"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	reflectorv1 "github.com/fluxcd/image-reflector-controller/api/v1"
	"github.com/fluxcd/pkg/auth"
	cache "github.com/fluxcd/pkg/cache"
	"github.com/fluxcd/pkg/git"
	"github.com/fluxcd/pkg/runtime/acl"
	"github.com/fluxcd/pkg/runtime/client"
	helper "github.com/fluxcd/pkg/runtime/controller"
	"github.com/fluxcd/pkg/runtime/events"
	feathelper "github.com/fluxcd/pkg/runtime/features"
	"github.com/fluxcd/pkg/runtime/leaderelection"
	"github.com/fluxcd/pkg/runtime/logger"
	"github.com/fluxcd/pkg/runtime/metrics"
	"github.com/fluxcd/pkg/runtime/pprof"
	"github.com/fluxcd/pkg/runtime/probes"
	"github.com/fluxcd/pkg/spiffe"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/spiffe/go-spiffe/v2/exp/brokerapi"

	imagev1 "github.com/fluxcd/image-automation-controller/api/v1"
	"github.com/fluxcd/image-automation-controller/internal/features"

	// +kubebuilder:scaffold:imports
	"github.com/fluxcd/image-automation-controller/internal/controller"
)

const (
	controllerName = "image-automation-controller"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(reflectorv1.AddToScheme(scheme))
	utilruntime.Must(sourcev1.AddToScheme(scheme))
	utilruntime.Must(imagev1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	const (
		tokenCacheDefaultMaxSize = 100
	)

	var (
		metricsAddr            string
		eventsAddr             string
		healthAddr             string
		clientOptions          client.Options
		aclOptions             acl.Options
		logOptions             logger.Options
		leaderElectionOptions  leaderelection.Options
		rateLimiterOptions     helper.RateLimiterOptions
		featureGates           feathelper.FeatureGates
		watchOptions           helper.WatchOptions
		concurrent             int
		tokenCacheOptions      cache.TokenFlags
		defaultServiceAccount  string
		authorizedEventServers []string
		spiffeBrokerEndpoint   string
		spiffeBrokerIDs        []string
	)

	flag.StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&eventsAddr, "events-addr", "", "The address of the events receiver.")
	flag.StringVar(&healthAddr, "health-addr", ":9440", "The address the health endpoint binds to.")
	flag.IntVar(&concurrent, "concurrent", 4, "The number of concurrent resource reconciles.")
	flag.StringVar(&defaultServiceAccount, auth.ControllerFlagDefaultServiceAccount,
		"", "Default service account to use for workload identity when not specified in resources.")
	flag.StringArrayVar(&authorizedEventServers, spiffe.ControllerFlagAuthorizedEventServerSPIFFEID, nil,
		"SPIFFE ID of an event server authorized to receive events. Can be repeated.")
	flag.StringVar(&spiffeBrokerEndpoint, spiffe.ControllerFlagSPIFFEBrokerEndpoint, "",
		"The gRPC URL of the SPIFFE Broker endpoint.")
	flag.StringArrayVar(&spiffeBrokerIDs, spiffe.ControllerFlagSPIFFEBrokerID, nil,
		"SPIFFE ID of the SPIFFE Broker endpoint. Can be repeated.")
	flag.StringSliceVar(&git.KexAlgos, "ssh-kex-algos", []string{},
		"The list of key exchange algorithms to use for ssh connections, arranged from most preferred to the least.")
	flag.StringSliceVar(&git.HostKeyAlgos, "ssh-hostkey-algos", []string{},
		"The list of hostkey algorithms to use for ssh connections, arranged from most preferred to the least.")

	clientOptions.BindFlags(flag.CommandLine)
	logOptions.BindFlags(flag.CommandLine)
	leaderElectionOptions.BindFlags(flag.CommandLine)
	aclOptions.BindFlags(flag.CommandLine)
	rateLimiterOptions.BindFlags(flag.CommandLine)
	featureGates.BindFlags(flag.CommandLine)
	watchOptions.BindFlags(flag.CommandLine)
	tokenCacheOptions.BindFlags(flag.CommandLine, tokenCacheDefaultMaxSize)

	flag.Parse()

	logger.SetLogger(logger.NewLogger(logOptions))

	ctx := ctrl.SetupSignalHandler()

	err := featureGates.WithLogger(setupLog).
		SupportedFeatures(features.FeatureGates())
	if err != nil {
		setupLog.Error(err, "unable to load feature gates")
		os.Exit(1)
	}

	watchNamespace := ""
	if !watchOptions.AllNamespaces {
		watchNamespace = os.Getenv("RUNTIME_NAMESPACE")
	}

	var disableCacheFor []ctrlclient.Object
	shouldCache, err := features.Enabled(features.CacheSecretsAndConfigMaps)
	if err != nil {
		setupLog.Error(err, "unable to check feature gate "+features.CacheSecretsAndConfigMaps)
		os.Exit(1)
	}
	if !shouldCache {
		disableCacheFor = append(disableCacheFor, &corev1.Secret{}, &corev1.ConfigMap{})
	}

	restConfig := client.GetConfigOrDie(clientOptions)

	watchSelector, err := helper.GetWatchSelector(watchOptions)
	if err != nil {
		setupLog.Error(err, "unable to configure watch label selector for manager")
		os.Exit(1)
	}

	leaderElectionID := fmt.Sprintf("%s-leader-election", controllerName)
	if watchOptions.LabelSelector != "" {
		leaderElectionID = leaderelection.GenerateID(leaderElectionID, watchOptions.LabelSelector)
	}

	mgrConfig := ctrl.Options{
		Scheme:                        scheme,
		HealthProbeBindAddress:        healthAddr,
		LeaderElection:                leaderElectionOptions.Enable,
		LeaderElectionReleaseOnCancel: leaderElectionOptions.ReleaseOnCancel,
		LeaseDuration:                 &leaderElectionOptions.LeaseDuration,
		RenewDeadline:                 &leaderElectionOptions.RenewDeadline,
		RetryPeriod:                   &leaderElectionOptions.RetryPeriod,
		LeaderElectionID:              leaderElectionID,
		Client: ctrlclient.Options{
			Cache: &ctrlclient.CacheOptions{
				DisableFor: disableCacheFor,
			},
		},
		Cache: ctrlcache.Options{
			ByObject: map[ctrlclient.Object]ctrlcache.ByObject{
				&imagev1.ImageUpdateAutomation{}: {Label: watchSelector},
			},
		},
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			ExtraHandlers: pprof.GetHandlers(),
		},
		Controller: ctrlcfg.Controller{
			RecoverPanic:            new(true),
			MaxConcurrentReconciles: concurrent,
		},
	}

	if watchNamespace != "" {
		mgrConfig.Cache.DefaultNamespaces = map[string]ctrlcache.Config{
			watchNamespace: ctrlcache.Config{},
		}
	}

	mgr, err := ctrl.NewManager(restConfig, mgrConfig)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	probes.SetupChecks(mgr, setupLog)

	var eventTLSConfig *tls.Config
	var spiffeBroker *brokerapi.Client
	if len(authorizedEventServers) > 0 || os.Getenv(brokerapi.SocketEnv) != "" || spiffeBrokerEndpoint != "" || len(spiffeBrokerIDs) > 0 {
		source, err := workloadapi.NewX509Source(ctx)
		if err != nil {
			setupLog.Error(err, "unable to create SPIFFE X.509 source")
			os.Exit(1)
		}
		defer func() {
			if err := source.Close(); err != nil {
				setupLog.Error(err, "unable to close SPIFFE X.509 source")
			}
		}()

		if len(authorizedEventServers) > 0 {
			eventTLSConfig, err = spiffe.BuildTLSConfig(source, authorizedEventServers...)
			if err != nil {
				setupLog.Error(err, "unable to configure SPIFFE mTLS for the event server")
				os.Exit(1)
			}
			setupLog.Info("event server will use inter-controller mTLS via SPIFFE", "spiffeIDs", authorizedEventServers)
		}

		if os.Getenv(brokerapi.SocketEnv) != "" || spiffeBrokerEndpoint != "" || len(spiffeBrokerIDs) > 0 {
			var opts []brokerapi.ClientOption
			if spiffeBrokerEndpoint != "" {
				opts = append(opts, brokerapi.WithAddr(spiffeBrokerEndpoint))
			}
			spiffeBroker, err = spiffe.NewBrokerAPIClient(ctx, spiffeBrokerIDs, source, opts...)
			if err != nil {
				setupLog.Error(err, "unable to create SPIFFE Broker client")
				os.Exit(1)
			}
			defer func() {
				if err := spiffeBroker.Close(); err != nil {
					setupLog.Error(err, "unable to close SPIFFE Broker client")
				}
			}()
			setupLog.Info("SPIFFE Broker API",
				"endpoint", spiffeBrokerEndpoint, "spiffeIDs", spiffeBrokerIDs)
		}
	}

	eventRecorderOpts := []events.RecorderOption{events.WithManager(mgr)}
	if eventTLSConfig != nil {
		eventRecorderOpts = append(eventRecorderOpts, events.WithTLSConfig(eventTLSConfig))
	}
	eventRecorder, err := events.NewRecorder(ctrl.Log, eventsAddr, controllerName, eventRecorderOpts...)
	if err != nil {
		setupLog.Error(err, "unable to create event recorder")
		os.Exit(1)
	}

	metricsH := helper.NewMetrics(mgr, metrics.MustMakeRecorder(), imagev1.ImageUpdateAutomationFinalizer)

	var tokenCache *cache.TokenCache
	if tokenCacheOptions.MaxSize > 0 {
		var err error
		tokenCache, err = cache.NewTokenCache(tokenCacheOptions.MaxSize,
			cache.WithMaxDuration(tokenCacheOptions.MaxDuration),
			cache.WithMetricsRegisterer(ctrlmetrics.Registry),
			cache.WithMetricsPrefix("gotk_token_"))
		if err != nil {
			setupLog.Error(err, "unable to create token cache")
			os.Exit(1)
		}
	}

	if err := (&controller.ImageUpdateAutomationReconciler{
		Client:                mgr.GetClient(),
		Recorder:              eventRecorder,
		Metrics:               metricsH,
		NoCrossNamespaceRef:   aclOptions.NoCrossNamespaceRefs,
		ControllerName:        controllerName,
		DefaultServiceAccount: defaultServiceAccount,
	}).SetupWithManager(ctx, mgr, controller.ImageUpdateAutomationReconcilerOptions{
		RateLimiter:  helper.GetRateLimiter(rateLimiterOptions),
		TokenCache:   tokenCache,
		SPIFFEBroker: spiffeBroker,
	}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ImageUpdateAutomation")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
