package cli

import (
	"errors"
	"slices"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/shared/localhome"
)

// A machine's list of who may start agents on it is one of its daemon's flags, which setup chooses. These
// change one entry of it for a command that lets someone in, as `cdrop hire start-here` does.

// starters is this machine's list of who may start agents on it, and whether it has a daemon installed
// whose list a command can change.
func starters() ([]string, bool) {
	share, ok := installedShare()
	return share.starters(), ok
}

// startFolders are the folders who, a hire, may start agents in here as its owner named them,
// and the folders this machine shares, which it starts them in when none were named.
func startFolders(who string) (named, shared []string) {
	home, err := localhome.Ensure()
	if err != nil {
		return nil, nil
	}
	list, _ := local.LoadFolders(home)
	for _, f := range list {
		shared = append(shared, f.Path)
	}
	return local.StartFolders(home)(who), shared
}

// setStartFolders names the folders who may start agents in here; none forgets them. The daemon reads
// them at every start, so nothing is restarted.
func setStartFolders(who string, dirs []string) error {
	home, err := localhome.Ensure()
	if err != nil {
		return err
	}
	return local.SetStartFolders(home, who, dirs)
}

// startArgs reports whether who, a hire, may give the agents it starts here arguments of
// their own.
func startArgs(who string) bool {
	home, err := localhome.Ensure()
	if err != nil {
		return false
	}
	return local.StartArgs(home)(who)
}

// setStartArgs lets who give the agents it starts here arguments of their own, or with on false stops it.
// The daemon reads it at every start, so nothing is restarted.
func setStartArgs(who string, on bool) error {
	home, err := localhome.Ensure()
	if err != nil {
		return err
	}
	return local.SetStartArgs(home, who, on)
}

// letStart adds who to those this machine lets start agents on it, or with on false takes it out, and
// restarts the daemon with the list. It reports whether the list changed: one that already says so is left.
func letStart(who string, on bool) (bool, error) {
	args, ok, err := serviceArgs()
	switch {
	case err != nil:
		return false, err
	case !ok:
		return false, errors.New("this machine has no daemon installed to change: run `cdrop setup`, or where you run the daemon yourself, give it --allow-start " + who)
	}
	share := shareFromArgs(args)
	list := share.starters()
	switch has := slices.Contains(list, who); {
	case on && (has || slices.Contains(list, agentapi.StartOrg)), !on && !has:
		return false, nil
	case on:
		list = append(list, who)
	default:
		list = slices.DeleteFunc(list, func(w string) bool { return w == who })
	}
	share.allowStart = list
	if args, err = share.daemonArgs(); err != nil {
		return false, err
	}
	if _, err := installService(args); err != nil {
		return false, err
	}
	return true, nil
}
