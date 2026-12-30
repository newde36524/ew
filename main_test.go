package main

import (
	"flag"
	"github.com/newde36524/ew/worker"
	"testing"
)

func TestPoolDefaults(t *testing.T) {
	for _, tt := range []struct {
		args []string
		list string
		warm int
	}{
		{nil, defaultWorkers, 2},
		{[]string{"-f", "x:443"}, "", 0},
		{[]string{"-token", "custom"}, "", 0},
		{[]string{"-preconnect", "0"}, defaultWorkers, 0},
		{[]string{"-workers", "a:443,b:443", "-token", "custom"}, "a:443,b:443", 2},
		{[]string{"-f", "x:443", "-preconnect", "1"}, "", 1},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.String("f", "", "")
		fs.String("token", "", "")
		list := fs.String("workers", "", "")
		n := fs.Int("preconnect", 0, "")
		if err := fs.Parse(tt.args); err != nil {
			t.Fatal(err)
		}
		got, warm := resolvePool(fs, *list, *n)
		if got != tt.list || warm != tt.warm {
			t.Fatal(tt.args, got, warm)
		}
		if err := new(worker.ProxyClientConfig).ConfigureWorkers(got); err != nil {
			t.Fatal(err)
		}
	}
}
