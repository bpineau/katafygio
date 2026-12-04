// Command katafygio archives Kubernetes configuration as it changes.
package main

import (
	"fmt"
	"os"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/bpineau/katafygio/cmd"
)

func main() {
	if err := cmd.New().ExecuteContext(ctrl.SetupSignalHandler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
