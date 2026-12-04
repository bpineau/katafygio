// Package cmd configures and runs the Katafygio command.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/labels"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/tools/clientcmd"
	api "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/bpineau/katafygio/internal/archive"
	"github.com/bpineau/katafygio/internal/controller"
	"github.com/bpineau/katafygio/internal/output"
)

func (o *options) run(ctx context.Context) error {
	if o.interval <= 0 || o.timeout <= 0 {
		return errors.New("commit interval and Git timeout must be positive")
	}
	if o.port < 0 || o.port > 65535 {
		return errors.New("probe port must be between 0 and 65535")
	}
	if o.namespace != "" && len(o.ExcludeNamespaces) > 0 {
		return errors.New("--namespace and --exclude-namespaces are mutually exclusive")
	}
	if err := output.ValidateRemote(o.remote); err != nil {
		return err
	}
	p, err := archive.NewPolicy(o.Rules)
	if err != nil {
		return err
	}
	selector, err := labels.Parse(o.filter)
	if err != nil {
		return fmt.Errorf("invalid label selector: %w", err)
	}
	if err = o.configureLogs(); err != nil {
		return err
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.kubeconfig
	overrides := &clientcmd.ConfigOverrides{
		CurrentContext: o.kubeContext,
		ClusterInfo:    api.Cluster{Server: o.apiServer},
	}
	loading := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	cfg, err := loading.ClientConfig()
	if err != nil {
		return err
	}
	// Discovery, direct lists and all informers share one API request budget.
	cfg.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(20, 40)
	cfg.UserAgent = "katafygio/" + version
	cluster, err := controller.New(cfg, p, o.namespace, selector.String())
	if err != nil {
		return err
	}
	cluster.Preview = o.dryRun
	id, alternate, err := cluster.Identity(ctx)
	if err != nil {
		return err
	}
	opts := output.Options{
		Directory:    o.directory,
		Source:       id,
		AlternateUID: alternate,
		Scope:        p.Scope(o.namespace, selector.String()),
		DryRun:       o.dryRun,
		Adopt:        o.adopt,
		AcceptScope:  o.acceptScope,
	}
	var sink interface {
		archive.Sink
		Close()
	}
	var publish manager.Runnable
	if o.noGit || o.dryRun {
		sink, err = output.Open(opts)
	} else {
		git, openErr := output.OpenGit(ctx, opts, o.remote, o.timeout)
		if openErr != nil {
			return openErr
		}
		sink = git
		publish = manager.RunnableFunc(
			func(ctx context.Context) error { return git.Run(ctx, o.interval) },
		)
	}
	if err != nil {
		return err
	}
	defer sink.Close()
	if o.migrate {
		migrator, ok := sink.(interface{ Migrate(context.Context) error })
		if !ok {
			return errors.New("destination has no file layout")
		}
		return migrator.Migrate(ctx)
	}
	if o.dump || o.dryRun {
		if err := cluster.Dump(ctx, sink); err != nil {
			return err
		}
		if preview, ok := sink.(interface{ Summary() map[string]int }); o.dryRun && ok {
			slog.Info("preview complete", "changes", preview.Summary())
		}
		return nil
	}
	return cluster.Run(ctx, cfg, sink, o.port, publish)
}

func (o *options) configureLogs() error {
	var level slog.Level
	if strings.EqualFold(o.logLevel, "warning") {
		o.logLevel = "warn"
	}
	if err := level.UnmarshalText([]byte(o.logLevel)); err != nil {
		return err
	}
	stream := os.Stderr
	switch o.logOutput {
	case "stdout":
		stream = os.Stdout
	case "stderr":
	default:
		return fmt.Errorf("unknown log output %q", o.logOutput)
	}
	h := slog.NewJSONHandler(stream, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(h))
	// controller-runtime accepts a logr.Logger and shares the same JSON handler.
	ctrl.SetLogger(logr.FromSlogHandler(h))
	return nil
}
