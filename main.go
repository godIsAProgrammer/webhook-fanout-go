package main

import (
	"log"
	"net/http"
	"os"

	"webhook-fanout-go/webhook"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8795"
	}
	server := webhook.NewServer(nil)
	log.Printf("webhook-fanout-go listening on %s", port)
	if err := http.ListenAndServe("0.0.0.0:"+port, server.Handler()); err != nil {
		log.Fatal(err)
	}
}
