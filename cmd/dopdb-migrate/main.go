// Command dopdb-migrate copies a namespace written by dopdb v0.2 into a new namespace
// on key layout v2. It only reads the old one, and without -apply writes nothing.
//
//	export DOPTIME_KVROCKS_URI=redis://localhost:6666
//	go run github.com/doptime/dopdb/cmd/dopdb-migrate -from appdb -to appdb3          # check
//	go run github.com/doptime/dopdb/cmd/dopdb-migrate -from appdb -to appdb3 -apply   # copy
//
// Then set `namespace = "appdb3"` in the configuration. To go back, set the old name.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/doptime/dopdb"
	"github.com/redis/go-redis/v9"
)

type renames map[string]string

func (r renames) String() string { return "" }
func (r renames) Set(s string) error {
	from, to, ok := strings.Cut(s, "=")
	if !ok || from == "" || to == "" {
		return fmt.Errorf("want old=new, got %q", s)
	}
	r[from] = to
	return nil
}

func main() {
	uri := flag.String("uri", os.Getenv("DOPTIME_KVROCKS_URI"), "redis:// URL (default $DOPTIME_KVROCKS_URI)")
	from := flag.String("from", "", "the v0.2 namespace; it is only read")
	to := flag.String("to", "", "the new namespace; it must be empty")
	apply := flag.Bool("apply", false, "copy; without it everything is read and checked, and nothing is written")
	rename := renames{}
	flag.Var(rename, "rename", "old=new, for a collection name v0.3 does not allow (repeatable)")
	flag.Parse()
	if *uri == "" || *from == "" || *to == "" {
		flag.Usage()
		os.Exit(2)
	}
	opt, err := redis.ParseURL(*uri)
	if err != nil {
		fail(err)
	}
	if p := os.Getenv("DOPTIME_KVROCKS_PASSWORD"); p != "" {
		opt.Password = p
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	rep, err := dopdb.MigrateV1(context.Background(), rdb, dopdb.MigrateOptions{From: *from, To: *to, Rename: rename, Apply: *apply})
	if rep != nil {
		fmt.Printf("%s -> %s\n%s\n", *from, *to, rep)
	}
	switch {
	case err != nil:
		fail(err)
	case len(rep.Problems) > 0:
		fail(fmt.Errorf("nothing was written: resolve the problems above first"))
	case !rep.Applied:
		fmt.Println("Checked, nothing written. Stop the writers and run again with -apply.")
	default:
		fmt.Printf("Done. Set namespace = %q in the configuration; %q is untouched.\n", *to, *from)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "dopdb-migrate:", err)
	os.Exit(1)
}
