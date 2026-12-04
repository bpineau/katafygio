package cmd

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"sigs.k8s.io/yaml"

	"github.com/bpineau/katafygio/internal/archive"
)

type options struct {
	migrate bool
	archive.Rules
	config, kubeconfig, kubeContext, apiServer string
	namespace, filter, directory, remote       string
	logLevel, logOutput                        string
	noGit, dump, dryRun, adopt, acceptScope    bool
	timeout, interval                          time.Duration
	port                                       int
}

var version = "dev"

// New returns the command with independent configuration and flags.
func New() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use:           "katafygio",
		Short:         "Archive Kubernetes configuration as it changes",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.load(cmd.Flags()); err != nil {
				return err
			}
			return o.run(cmd.Context())
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(c.OutOrStdout(), "katafygio version", version)
			return err
		},
	})
	f := cmd.Flags()
	f.SetNormalizeFunc(func(_ *pflag.FlagSet, s string) pflag.NormalizedName {
		if s == "kube-config" {
			s = "kubeconfig"
		}
		return pflag.NormalizedName(s)
	})
	f.StringVarP(&o.config, "config", "c", "", "YAML configuration file")
	f.StringVarP(&o.kubeconfig, "kubeconfig", "k", "",
		"Kubernetes configuration path (alias --kube-config)")
	f.StringVarP(&o.kubeContext, "context", "q", "", "Kubernetes configuration context")
	f.StringVarP(&o.apiServer, "api-server", "s", "", "Kubernetes API server URL override")
	f.StringVarP(&o.namespace, "namespace", "a", "",
		"Archive namespaced resources in this namespace")
	f.StringVarP(&o.filter, "filter", "l", "", "Kubernetes label selector")
	f.StringVar(&o.Profile, "profile", "quiet", "Selection defaults: quiet or legacy")
	f.BoolVar(&o.ExcludeHelmReleases, "exclude-helm-releases", false,
		"Exclude Helm release records stored in core ConfigMaps")
	f.BoolVar(&o.IncludeSecrets, "include-secrets", false, "Archive core Secret payloads")
	f.BoolVarP(&o.IgnoreOwned, "exclude-having-owner-ref", "w", true,
		"Exclude objects with owner references")
	f.StringSliceVar(&o.OnlyKinds, "only-kind", nil,
		"Watch only these resources (useful with restricted RBAC)")
	f.StringSliceVar(&o.IncludeKinds, "include-kind", nil,
		"Include a resource excluded by the profile")
	f.StringSliceVarP(&o.ExcludeKinds, "exclude-kind", "x", nil,
		"Additional resource exclusions. Quiet profile defaults: "+
			strings.Join(archive.DefaultExclusions(), ", "))
	f.StringSliceVarP(&o.ExcludeObjects, "exclude-object", "y", nil,
		"Exclude kind:namespace/name or resource.group:namespace/name")
	f.StringSliceVarP(&o.ExcludeNamespaces, "exclude-namespaces", "z", nil,
		"Exclude namespaces matching a regular expression")
	f.StringVarP(&o.directory, "local-dir", "e", "./kubernetes-backup", "Archive directory")
	f.StringVarP(&o.remote, "git-url", "g", "", "Git remote URL")
	f.DurationVarP(&o.timeout, "git-timeout", "t", 5*time.Minute, "Timeout per Git operation")
	f.DurationVar(&o.interval, "commit-interval", 10*time.Second,
		"Minimum interval between automatic Git commits")
	f.BoolVarP(&o.noGit, "no-git", "n", false, "Use the filesystem backend")
	f.BoolVarP(&o.dump, "dump-only", "m", false, "Archive the current selection once and exit")
	f.BoolVarP(&o.dryRun, "dry-run", "d", false, "Preview the current selection and exit")
	f.BoolVar(&o.migrate, "migrate-layout", false,
		"Move adopted manifest files to the group-qualified layout and exit")
	f.BoolVar(&o.adopt, "adopt-existing", false, "Adopt matching v0.8 manifest paths")
	f.BoolVar(&o.acceptScope, "accept-scope-change", false,
		"Accept a new archive selection for this cluster")
	f.StringVarP(&o.logLevel, "log-level", "v", "info",
		"Minimum log level: debug, info, warn or error")
	f.StringVarP(&o.logOutput, "log-output", "o", "stderr",
		"Structured log destination: stderr or stdout")
	f.IntVarP(&o.port, "healthcheck-port", "p", 0,
		"Serve health probes and metrics on this port (0 disables)")
	return cmd
}

func (o *options) load(flags *pflag.FlagSet) error {
	path := o.config
	if path == "" {
		path = os.Getenv("KF_CONFIG")
	}
	var values map[string]any
	var paths []string
	if path != "" {
		paths = []string{path}
	} else {
		paths = []string{"/etc/katafygio/katafygio.yaml"}
		if home, err := os.UserHomeDir(); err == nil {
			paths = append(paths, filepath.Join(home, "katafygio.yaml"))
		}
		paths = append(paths, "katafygio.yaml")
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) && path == "" {
			continue
		}
		if err != nil {
			return err
		}
		if err = yaml.UnmarshalStrict(data, &values); err != nil {
			return fmt.Errorf("invalid configuration %s: %w", p, err)
		}
		break
	}
	settings := make(map[string]any, len(values))
	for name, value := range values {
		flag := flags.Lookup(name)
		if flag == nil || name == "config" {
			return fmt.Errorf("unknown configuration setting %q", name)
		}
		if _, exists := settings[flag.Name]; exists {
			return fmt.Errorf("duplicate configuration setting %q", flag.Name)
		}
		settings[flag.Name] = value
	}
	var loadErr error
	ownerSet := flags.Changed("exclude-having-owner-ref")
	flags.VisitAll(func(f *pflag.Flag) {
		if f.Changed || loadErr != nil {
			return
		}
		key := "KF_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		raw, fromEnv := os.LookupEnv(key)
		if f.Name == "kubeconfig" && !fromEnv {
			raw, fromEnv = os.LookupEnv("KF_KUBE_CONFIG")
		}
		value, fromFile := settings[f.Name]
		switch {
		case fromEnv:
			if list, isSlice := f.Value.(pflag.SliceValue); isSlice {
				fields := strings.FieldsFunc(raw, func(r rune) bool {
					return r == ',' || r == ' '
				})
				loadErr = list.Replace(fields)
			} else {
				loadErr = f.Value.Set(raw)
			}
			if loadErr != nil {
				loadErr = fmt.Errorf("invalid environment setting %s", key)
			}
		case fromFile:
			if loadErr = setValue(f, value); loadErr != nil {
				loadErr = fmt.Errorf("invalid setting %s", f.Name)
			}
		default:
			return
		}
		ownerSet = ownerSet || f.Name == "exclude-having-owner-ref"
	})
	if o.Profile == "legacy" && !ownerSet {
		o.IgnoreOwned = false
	}
	return loadErr
}

func setValue(f *pflag.Flag, value any) error {
	if s, ok := f.Value.(pflag.SliceValue); ok {
		var vals []string
		switch v := value.(type) {
		case []any:
			for _, e := range v {
				val, ok := e.(string)
				if !ok {
					return errors.New("expected strings")
				}
				vals = append(vals, val)
			}
		case string:
			if v != "" {
				var err error
				vals, err = csv.NewReader(strings.NewReader(v)).Read()
				if err != nil {
					return err
				}
			}
		default:
			return errors.New("expected a list")
		}
		return s.Replace(vals)
	}
	return f.Value.Set(fmt.Sprint(value))
}
