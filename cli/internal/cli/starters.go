package cli

import (
	"errors"
	"slices"

	"contextdrop.dev/context-drop/internal/pool"
)

// A machine's list of who may start agents on it is one of its daemon's flags, which setup chooses. These
// change one entry of it for a command that lets someone in, as `cdrop agent start-here` does.

// starters is this machine's list of who may start agents on it, and whether it has a daemon installed
// whose list a command can change.
func starters() ([]string, bool) {
	share, ok := installedShare()
	return share.starters(), ok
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
	case on && (has || slices.Contains(list, pool.StartOrg)), !on && !has:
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
