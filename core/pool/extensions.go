package pool

import (
	"contextdrop.dev/context-drop/extensions/sdk"
)

// ExtensionInfo is one row returned by `POST /v1/{org}/extensions` (`cdrop extension list`).
type ExtensionInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Remote      bool   `json:"remote"`
	// Kind is "mcp" for an MCP server, which may share its name with another extension.
	Kind      string            `json:"kind,omitempty"`
	URL       string            `json:"url,omitempty"`
	Connected bool              `json:"connected"`
	Detail    string            `json:"detail,omitempty"`
	Features  []sdk.Feature     `json:"features,omitempty"`
	Needs     []sdk.Need        `json:"needs,omitempty"`
	Targets   []sdk.TargetSpec  `json:"targets,omitempty"`
	Commands  []sdk.CommandSpec `json:"commands,omitempty"`
	Tools     []sdk.ToolSpec    `json:"tools,omitempty"`
}

// AddedServer is an MCP server as adding, refreshing or editing it answers.
type AddedServer struct {
	Kind      string      `json:"kind"` // "mcp"
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Title     string      `json:"title"`
	URL       string      `json:"url"`
	Connected bool        `json:"connected"`
	Machines  bool        `json:"machines"`
	Tools     []AddedTool `json:"tools"`
	// ConnectURL is where an owner signs in, when that is left to do.
	ConnectURL string `json:"connect_url,omitempty"`
}

// AddedTool is one of its tools, by the name hires are given it by.
type AddedTool struct {
	Name     string `json:"name"`
	ReadOnly bool   `json:"read_only"`
}

// ExtensionCatalog is returned by `POST /v1/{org}/extensions/catalog` for MCP servers and agents.
type ExtensionCatalog struct {
	// Tools are the active tools for the requested audience whose owning extension is connected.
	Tools []sdk.RegisteredTool `json:"tools"`
	// SendTargets describes every connected send-capable extension for building the MCP `send` tool.
	SendTargets []sdk.SendTargetInfo `json:"send_targets"`
}
