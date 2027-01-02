package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"hanzo.ai/kv/internal/customvet/checks/setval"
)

func main() {
	multichecker.Main(
		setval.Analyzer,
	)
}
