// Command ci-plane-cache is the job cache of a worker (internal/cache). It
// is part of the runner image, so a worker needs no further image for it.
//
//	ci-plane-cache serve <dir>             run the cache
//	ci-plane-cache set <MB> <free MB>      change its limits, print its state
//	ci-plane-cache ping                    succeed if it runs
//	ci-plane-cache version                 print which build this is
//
// set and ping talk to the running cache through a socket in its container,
// which jobs cannot reach.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/cache"
)

const socket = "/tmp/ci-plane-cache.sock"

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Fatal("ci-plane-cache: ", err)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "serve":
		return serve(args[1])
	case len(args) == 3 && args[0] == "set":
		return ask("/set?cap=" + args[1] + "&free=" + args[2])
	case len(args) == 1 && args[0] == "ping":
		return ask("/ping")
	case len(args) == 1 && args[0] == "version":
		v, err := cache.Version()
		if err == nil {
			fmt.Println(v)
		}
		return err
	}
	return errors.New("usage: serve <dir> | set <MB> <free MB> | ping | version")
}

func serve(dir string) error {
	c, err := cache.New(dir, log.Printf)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	admin := http.NewServeMux()
	admin.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, cache.Abilities+"\n") })
	admin.HandleFunc("GET /set", func(w http.ResponseWriter, r *http.Request) {
		mb, err1 := strconv.ParseInt(r.FormValue("cap"), 10, 64)
		free, err2 := strconv.ParseInt(r.FormValue("free"), 10, 64)
		if err1 != nil || err2 != nil || mb < 0 || free < 0 || mb > 1<<40 || free > 1<<40 {
			http.Error(w, "the limits are not numbers", http.StatusBadRequest)
			return
		}
		c.SetLimits(mb<<20, free<<20)
		_ = json.NewEncoder(w).Encode(c.Stats())
	})
	_ = os.Remove(socket)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	jobs := &http.Server{Addr: ":" + strconv.Itoa(cache.Port), Handler: c, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: log.New(io.Discard, "", 0)}
	errs := make(chan error, 2)
	go func() { errs <- http.Serve(l, admin) }()
	go func() { errs <- jobs.ListenAndServe() }()
	go func() {
		for i := 1; ; i++ {
			time.Sleep(3 * time.Second)
			if i%20 == 0 {
				c.Tidy()
			} else {
				c.GiveWay()
			}
		}
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jobs.Shutdown(sctx)
		return nil
	}
}

// ask sends a command to the running cache and prints its answer.
func ask(path string) error {
	cl := http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	resp, err := cl.Get("http://cache" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New(string(b))
	}
	_, err = os.Stdout.Write(b)
	return err
}
