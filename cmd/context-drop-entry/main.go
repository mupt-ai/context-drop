package main

import (
	"log"
	"net/http"

	"contextdrop.dev/context-drop/mods/home"

	"time"
)

func main() {
	s := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(home.Entry), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(s.ListenAndServe())
}
