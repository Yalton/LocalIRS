package main

import (
	"flag"
	"fmt"
	"os"

	"localirs/internal/sweep"
)

func main() {
	mode := flag.String("mode", "compat", "validation mode: compat (requires unavailable storage evidence) or real (accepts healthy real slow captures)")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: slow-compat-validate [-mode compat|real] <payload.json>")
		os.Exit(2)
	}

	raw, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "read payload: %v\n", err)
		os.Exit(1)
	}
	switch *mode {
	case "compat":
		err = sweep.ValidateSlowCompatPayload(raw)
	case "real":
		err = sweep.ValidateSlowPayload(raw)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q (want compat or real)\n", *mode)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "validate payload: %v\n", err)
		os.Exit(1)
	}
}
