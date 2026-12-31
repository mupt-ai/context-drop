package hires

import (
	"cmp"
	"encoding/xml"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// messagePrefix is built only from the server's origin, never by parsing a
// display name, a tool request or the text the sender supplied.
func messagePrefix(in agentapi.LocalSend, id string) string {
	o := in.Origin
	if o == nil || o.App != nil || (!o.Human && o.Message == nil) {
		return ""
	}
	d := sdk.MessageDetails{Source: "web", Sender: cmp.Or(o.Owner, o.Requester), Channel: in.ID, ReplyTo: in.ReplyTo}
	if o.Message != nil {
		d = *o.Message
	}
	if strings.HasPrefix(in.ReplyTo, "web:") && o.Human {
		d.ReplyTo, d.ID = in.ReplyTo, strings.TrimPrefix(in.ReplyTo, "web:")
	}
	d.ID = cmp.Or(d.ID, id)
	d.Thread = cmp.Or(d.Thread, d.Channel, d.ID)
	data, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"message"`
		sdk.MessageDetails
	}{MessageDetails: d})
	if err != nil {
		return ""
	}
	return string(data) + "\n"
}
