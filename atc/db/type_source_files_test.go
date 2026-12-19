package db_test

import (
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// typeSourceFiles names the production files that hold a type's code: the
// type's own file (build.go) and every file beside it whose name extends it
// (build_*.go), never a _test.go file. A structural guard that forbids a call
// or counts call sites in a type's code scans these rather than one file by
// name, so a declaration moved into a new build_*.go file stays under the
// guard. A name starting with one of except belongs to another type (the
// pipeline-run files beside pipeline.go) and is left out.
//
// Ginkgo runs with the package directory as the working directory, so the
// names are relative to it, as os.ReadFile and parser.ParseFile take them.
func typeSourceFiles(stem string, except ...string) []string {
	GinkgoHelper()
	matches, err := filepath.Glob(stem + "_*.go")
	Expect(err).NotTo(HaveOccurred())
	files := []string{stem + ".go"}
	for _, name := range matches {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		if slices.ContainsFunc(except, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		files = append(files, name)
	}
	return files
}
