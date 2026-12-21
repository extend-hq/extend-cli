package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	extend "github.com/extend-hq/extend-go-sdk"
	sdkclient "github.com/extend-hq/extend-go-sdk/client"

	"github.com/extend-hq/extend-cli/internal/extendx"
)

// minPackageFiles and maxPackageFiles are the API's limits on the files
// of one package run, for extract and workflow runs alike.
const (
	minPackageFiles   = 2
	maxPackageFiles   = 50
	maxFilePageRanges = 100
)

// packageFlags are the --package and --files-from flags of the verbs that
// can process several files together in one run.
type packageFlags struct {
	enabled   bool
	filesFrom string
}

func (f *packageFlags) attach(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.enabled, "package", false, fmt.Sprintf("Process all the inputs (%d-%d) together in one run, with one result", minPackageFiles, maxPackageFiles))
	cmd.Flags().StringVar(&f.filesFrom, "files-from", "", "With --package, read inputs from this file, one path/URL/id per line ('-' for stdin)")
}

// inputs checks how the inputs were given and returns the package's
// inputs, or nil for an ordinary single-input run. batchCmd is the
// one-run-per-file command the errors point to.
func (f *packageFlags) inputs(verb, batchCmd string, args []string) (*packageInputs, error) {
	if f.enabled {
		return &packageInputs{args: args, filesFrom: f.filesFrom}, nil
	}
	if f.filesFrom != "" {
		return nil, fmt.Errorf("--files-from needs --package; to run each listed file on its own, use '%s --files-from'", batchCmd)
	}
	if len(args) > 1 {
		return nil, fmt.Errorf("%s takes one input, got %d: pass --package to process them together in one run, or use '%s' for one run per file", verb, len(args), batchCmd)
	}
	return nil, nil
}

// packageInputs are a package run's inputs as given: arguments, then the
// lines of a --files-from list, plus optional per-file page ranges.
type packageInputs struct {
	args      []string
	filesFrom string
	filePages []string
}

// resolve reads the inputs and checks them against the API's limits
// before uploading anything, then uploads or resolves them in parallel,
// keeping their order.
func (p *packageInputs) resolve(ctx context.Context, app *App, cli *sdkclient.Client, password string) ([]extendx.FileRef, error) {
	inputs, err := readInputList(p.args, p.filesFrom)
	if err != nil {
		return nil, err
	}
	if len(inputs) < minPackageFiles {
		return nil, fmt.Errorf("--package needs at least %d inputs (as arguments or with --files-from), got %d", minPackageFiles, len(inputs))
	}
	if len(inputs) > maxPackageFiles {
		return nil, fmt.Errorf("--package takes at most %d inputs, got %d", maxPackageFiles, len(inputs))
	}
	rangesByFile, err := parseFilePages(p.filePages, len(inputs))
	if err != nil {
		return nil, err
	}
	// Every input is checked before any is uploaded, so a missing file
	// doesn't leave the others uploaded for nothing.
	seen := make(map[string]string, len(inputs))
	for _, in := range inputs {
		_, path, err := extendx.ResolveInput(in)
		if err != nil {
			return nil, err
		}
		key := in
		if path != "" && path != "-" {
			if abs, err := filepath.Abs(path); err == nil {
				key = abs
			}
		}
		if first, dup := seen[key]; dup {
			if first == in {
				return nil, fmt.Errorf("%s is listed twice; a package can include each file only once", in)
			}
			return nil, fmt.Errorf("%s and %s are the same file; a package can include each file only once", first, in)
		}
		seen[key] = in
	}
	refs, err := uploadAllOrResolve(ctx, app, cli, inputs, password)
	if err != nil {
		return nil, err
	}
	for idx, ranges := range rangesByFile {
		refs[idx].PageRanges = ranges
	}
	return refs, nil
}

// parseFilePages parses repeatable --file-pages specs of the form
// "<1-based-index>=<ranges>" (e.g. "1=1-3,5") into 0-based file indexes.
func parseFilePages(specs []string, totalFiles int) (map[int][]*extend.PageRangesItem, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[int][]*extend.PageRangesItem, len(specs))
	for _, spec := range specs {
		idxStr, rangesStr, ok := strings.Cut(spec, "=")
		if !ok || strings.TrimSpace(idxStr) == "" || strings.TrimSpace(rangesStr) == "" {
			return nil, fmt.Errorf("--file-pages %q: expected <file-number>=<ranges> (e.g. 1=1-3,5)", spec)
		}
		n, err := strconv.Atoi(strings.TrimSpace(idxStr))
		if err != nil || n < 1 || n > totalFiles {
			return nil, fmt.Errorf("--file-pages %q: file number must be between 1 and %d", spec, totalFiles)
		}
		ranges, err := parsePageRangeList(rangesStr, spec)
		if err != nil {
			return nil, err
		}
		out[n-1] = append(out[n-1], ranges...)
		if len(out[n-1]) > maxFilePageRanges {
			return nil, fmt.Errorf("--file-pages: file %d has %d ranges; maximum is %d per file", n, len(out[n-1]), maxFilePageRanges)
		}
	}
	return out, nil
}

func parsePageRangeList(raw, spec string) ([]*extend.PageRangesItem, error) {
	parts := strings.Split(raw, ",")
	ranges := make([]*extend.PageRangesItem, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("--file-pages %q: empty page range", spec)
		}
		var start, end int
		var err error
		if s, e, hasDash := strings.Cut(part, "-"); hasDash {
			start, err = strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				return nil, fmt.Errorf("--file-pages %q: invalid page range %q", spec, part)
			}
			end, err = strconv.Atoi(strings.TrimSpace(e))
			if err != nil {
				return nil, fmt.Errorf("--file-pages %q: invalid page range %q", spec, part)
			}
		} else {
			start, err = strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("--file-pages %q: invalid page %q", spec, part)
			}
			end = start
		}
		if start < 1 || end < start {
			return nil, fmt.Errorf("--file-pages %q: page range %q must have start >= 1 and end >= start", spec, part)
		}
		ranges = append(ranges, &extend.PageRangesItem{Start: start, End: end})
	}
	return ranges, nil
}

// oneInput is the argument check for a verb that takes a single input
// and has a batch form for several. optional allows no input, for verbs
// that also take --text.
func oneInput(verb string, optional bool) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		switch {
		case len(args) > 1:
			return fmt.Errorf("%s takes one input, got %d: use 'extend %s batch' for one run per file", verb, len(args), verb)
		case len(args) == 0 && !optional:
			return fmt.Errorf("%s needs an input: a file path, file_xxx ID or https:// URL", verb)
		}
		return nil
	}
}
