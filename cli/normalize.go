package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"code-markdocx/pkg/nameutil"
)

func RunNormalizeName(args []string) int {
	fs := flag.NewFlagSet("normalize-name", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "用法: code-markdocx-server normalize-name <filename>")
		return 2
	}
	res := nameutil.NormalizeFilename(fs.Arg(0), nil)
	data, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(data))
	return 0
}
