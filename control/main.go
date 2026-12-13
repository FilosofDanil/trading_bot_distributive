// control: the Telegram bot (ported from Engine/lossguard) that watches a Binance USD-M futures account every
// 10 seconds, alerts at a 10% daily loss and closes everything + blocks trading for 24h at 20%. The bot itself is
// package app; in production it runs inside the trader service together with the trading bots (trader/).
// Secrets come from the environment (Railway variables); .env is local-only.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // IANA zones on Windows

	"control/app"
)

func main() {
	envFile := flag.String("env", ".env", "optional local .env file (ignored when absent)")
	checkOnly := flag.Bool("check", false, "validate config and Telegram token, then exit")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.Run(ctx, app.Options{EnvFile: *envFile, CheckOnly: *checkOnly, Version: "control"}); err != nil {
		log.Fatal(err)
	}
}
