package main

import (
	"os"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/storage"
)

func mailboxes() []modkit.Definition {
	schema := storage.Schema{Mod: "messages", Migrations: messages.Migrations(), Statements: messages.Statements()}
	return []modkit.Definition{storage.Postgres(os.Getenv("DATABASE_URL"), namespace, schema), messages.Mod()}
}
