// Command scripted-model is a model endpoint for live checks that must not
// depend on a real model. A request whose system text or first user message
// carries "scripted-model:<name>" is answered from the script <name>.yaml in
// the scripts directory, one step a model turn. Every other request is passed
// through to the upstream model server, when one is configured.
//
// It serves the Anthropic Messages API, Chat Completions, the OpenAI
// Responses API and the Gemini API on -listen, and its record of recent
// requests (GET /requests, GET /healthz) on -record-listen, which should be
// reachable from the host only. The record holds no header, key or
// conversation text.
//
// Keys are read from environment variables named by flags, never from the
// command line:
//
//	scripted-model -scripts ./scripts -key-env SCRIPTED_MODEL_KEY \
//	  -upstream http://model-server:8000/v1 -upstream-model my-model \
//	  -upstream-key-env UPSTREAM_KEY
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/internal/scriptedservice"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "scripted-model:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("scripted-model", flag.ContinueOnError)
	listen := fs.String("listen", ":8080", "address the model API is served on")
	recordListen := fs.String("record-listen", "127.0.0.1:8081", "address the record of requests is served on; empty serves none")
	scriptsDir := fs.String("scripts", "scripts", "directory of <name>.yaml scripts")
	keyEnv := fs.String("key-env", "", "environment variable holding the key every client must present; empty accepts any key")
	upstream := fs.String("upstream", "", "base URL of the model server unmarked requests pass through to, such as http://host:8000/v1; empty refuses them")
	upstreamModel := fs.String("upstream-model", "", "model id put in place of the one a passed-through request names")
	upstreamKeyEnv := fs.String("upstream-key-env", "", "environment variable holding the upstream model server's key")
	upstreamAPIs := fs.String("upstream-apis", "chat-completions,responses", "wire APIs the upstream serves, of anthropic, chat-completions, responses")
	recordSize := fs.Int("record-size", scriptedservice.DefaultRecordSize, "number of requests the record keeps")
	if err := fs.Parse(args); err != nil {
		return err
	}

	scripts, err := scriptedservice.LoadScripts(*scriptsDir)
	if err != nil {
		return fmt.Errorf("scripts: %w", err)
	}
	cfg := scriptedservice.Config{Scripts: scripts, RecordSize: *recordSize}
	if *keyEnv != "" {
		if cfg.Key = os.Getenv(*keyEnv); cfg.Key == "" {
			return fmt.Errorf("%s is empty", *keyEnv)
		}
	}
	if *upstream != "" {
		if cfg.Key == "" {
			return fmt.Errorf("-upstream needs -key-env: without a key of its own the endpoint spends the upstream's for anyone who reaches it")
		}
		up := &scriptedservice.Upstream{BaseURL: *upstream, Model: *upstreamModel}
		if *upstreamKeyEnv != "" {
			if up.Key = os.Getenv(*upstreamKeyEnv); up.Key == "" {
				return fmt.Errorf("%s is empty", *upstreamKeyEnv)
			}
		}
		for _, name := range strings.Split(*upstreamAPIs, ",") {
			api, ok := apiNamed(strings.TrimSpace(name))
			if !ok {
				return fmt.Errorf("-upstream-apis: %q is not a wire API", name)
			}
			up.APIs = append(up.APIs, api)
		}
		cfg.Upstream = up
	}

	svc := scriptedservice.New(cfg)
	servers := []*http.Server{{Addr: *listen, Handler: svc, ReadHeaderTimeout: 30 * time.Second, ReadTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}}
	if *recordListen != "" {
		servers = append(servers, &http.Server{Addr: *recordListen, Handler: svc.RecordHandler(), ReadHeaderTimeout: 10 * time.Second})
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	log.Printf("scripted-model: %d script(s), serving %s, passing unmarked requests %s", len(scripts), *listen, passing(cfg.Upstream))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	svc.Close()
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shut)
	}
	return err
}

func passing(up *scriptedservice.Upstream) string {
	if up == nil {
		return "nowhere (they are refused)"
	}
	return "through to the upstream"
}

func apiNamed(name string) (scriptedmodel.API, bool) {
	for _, a := range []scriptedmodel.API{scriptedmodel.Anthropic, scriptedmodel.ChatCompletions, scriptedmodel.Responses} {
		if a.String() == name {
			return a, true
		}
	}
	return scriptedmodel.Unknown, false
}
