package main

import (
	"fmt"
	"os"

	"github.com/danhper/indexed-sessions/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
