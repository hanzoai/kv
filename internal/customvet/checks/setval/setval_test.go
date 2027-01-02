package setval_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"hanzo.ai/kv/internal/customvet/checks/setval"
)

func Test(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, setval.Analyzer, "a")
}
