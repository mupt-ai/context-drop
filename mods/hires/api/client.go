package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name               = "hires"
	CreateMethod       = Name + ".create"
	ReadSettingsMethod = Name + ".readSettings"
	UpdateMethod       = Name + ".update"
	GetMethod          = Name + ".get"
	ListMethod         = Name + ".list"
	DelegateMethod     = Name + ".delegate"
	PauseMethod        = Name + ".pause"
	ResumeMethod       = Name + ".resume"
	FireMethod         = Name + ".fire"
	SendMethod         = Name + ".send"
	HistoryMethod      = Name + ".history"
	ReadMemoryMethod   = Name + ".readMemory"
	ClaimMethod        = Name + ".claim"
	RenewMethod        = Name + ".renew"
	FinishMethod       = Name + ".finish"
)

func Create(ctx modkit.Invoker, in CreateInput) (Hire, error) {
	return modkit.Invoke[Hire](ctx, CreateMethod, in)
}

func ReadSettings(ctx modkit.Invoker, id string) (Settings, error) {
	return modkit.Invoke[Settings](ctx, ReadSettingsMethod, ByID{ID: id})
}

func Update(ctx modkit.Invoker, in Settings) (Hire, error) {
	return modkit.Invoke[Hire](ctx, UpdateMethod, in)
}

func Get(ctx modkit.Invoker, in string) (Hire, error) {
	return modkit.Invoke[Hire](ctx, GetMethod, ByID{ID: in})
}

func List(ctx modkit.Invoker, in ListInput) ([]Hire, error) {
	return modkit.Invoke[[]Hire](ctx, ListMethod, in)
}

func Delegate(ctx modkit.Invoker, in DelegateInput) (Hire, error) {
	return modkit.Invoke[Hire](ctx, DelegateMethod, in)
}

func Pause(ctx modkit.Invoker, in string) (Hire, error) {
	return modkit.Invoke[Hire](ctx, PauseMethod, ByID{ID: in})
}

func Resume(ctx modkit.Invoker, in string) (Hire, error) {
	return modkit.Invoke[Hire](ctx, ResumeMethod, ByID{ID: in})
}

func Fire(ctx modkit.Invoker, in string) (Hire, error) {
	return modkit.Invoke[Hire](ctx, FireMethod, ByID{ID: in})
}

func Send(ctx modkit.Invoker, in SendInput) (Turn, error) {
	return modkit.Invoke[Turn](ctx, SendMethod, in)
}

func History(ctx modkit.Invoker, in HistoryInput) ([]Turn, error) {
	return modkit.Invoke[[]Turn](ctx, HistoryMethod, in)
}

func ReadMemory(ctx modkit.Invoker, in string) (Memory, error) {
	return modkit.Invoke[Memory](ctx, ReadMemoryMethod, ByID{ID: in})
}

func Claim(ctx modkit.Invoker, in string) (Work, error) {
	return modkit.Invoke[Work](ctx, ClaimMethod, ByID{ID: in})
}

func Renew(ctx modkit.Invoker, in RenewInput) (Renewal, error) {
	return modkit.Invoke[Renewal](ctx, RenewMethod, in)
}

func Finish(ctx modkit.Invoker, in FinishInput) (Turn, error) {
	return modkit.Invoke[Turn](ctx, FinishMethod, in)
}
