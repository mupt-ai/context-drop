// Command remote-mod demonstrates a mod deployed as a separate relay provider.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"contextdrop.dev/context-drop/sdk"
)

func main() {
	greeting := flag.String("greeting", "Hello", "greeting returned by this version")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c, err := sdk.New(os.Getenv("CDROP_RELAY_URL"), os.Getenv("RELAY_PROVIDER_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	text := json.RawMessage(`{"type":"string"}`)
	if err := c.ServeProvider(ctx, sdk.ProviderOptions{}, sdk.Export{
		Method: sdk.Method{Name: "greeter.greet", Description: "Greet someone by name", Input: text, Output: text},
		Handle: func(_ *sdk.ProviderCall, input json.RawMessage) (json.RawMessage, error) {
			var name string
			if err := json.Unmarshal(input, &name); err != nil {
				return nil, err
			}
			return json.Marshal(*greeting + ", " + name + "!")
		},
	}); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
