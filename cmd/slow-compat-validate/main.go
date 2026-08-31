package main

import (
	"fmt"
	"os"

	"localirs/internal/sweep"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: slow-compat-validate <payload.json>")
		os.Exit(2)
	}

	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "read payload: %v\n", err)
		os.Exit(1)
	}
	if err := sweep.ValidateSlowCompatPayload(raw); err != nil {
		fmt.Fprintf(os.Stderr, "validate payload: %v\n", err)
		os.Exit(1)
	}
}
