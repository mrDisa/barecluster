package main

import (
	"barecluster/internal/cluster"
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: barecluster controller|agent|workload")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "workload":
		err = cluster.Workload(ctx)
	case "controller":
		f := flag.NewFlagSet("controller", flag.ExitOnError)
		listen := f.String("listen", "127.0.0.1:8080", "HTTP bind address")
		bootstrap := f.String("bootstrap", "", "initial service map, used only when state is absent")
		state := f.String("state", "state/controller.json", "durable desired-state JSON")
		_ = f.Parse(os.Args[2:])
		var t string
		t, err = cluster.TokenFromEnv()
		if err == nil {
			var c *cluster.Controller
			c, err = cluster.NewController(t, *state)
			if err == nil {
				err = c.Bootstrap(*bootstrap)
			}
			if err == nil {
				err = c.Run(ctx, *listen)
			}
		}
	case "agent":
		f := flag.NewFlagSet("agent", flag.ExitOnError)
		cfg := cluster.AgentConfig{}
		f.StringVar(&cfg.ID, "id", "node1", "unique node ID")
		f.StringVar(&cfg.Listen, "listen", "127.0.0.1:9091", "private bind address")
		f.StringVar(&cfg.Advertise, "advertise", "http://127.0.0.1:9091", "controller-reachable agent URL")
		f.StringVar(&cfg.Controller, "controller", "http://127.0.0.1:8080", "controller URL")
		f.StringVar(&cfg.Executable, "allow-executable", "/opt/barecluster/barecluster", "allowed workload executable")
		_ = f.Parse(os.Args[2:])
		cfg.Token, err = cluster.TokenFromEnv()
		if err == nil {
			err = cluster.NewAgent(cfg).Run(ctx)
		}
	default:
		log.Fatal("unknown command")
	}
	if err != nil {
		log.Fatal(err)
	}
}
