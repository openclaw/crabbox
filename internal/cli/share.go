package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

func (a App) share(ctx context.Context, args []string) error {
	fs := newFlagSet("share", a.Stderr)
	id := fs.String("id", "", "lease id or slug")
	var users stringListFlag
	fs.Var(&users, "user", "owner identity to share with; repeatable")
	org := fs.Bool("org", false, "share with the lease org")
	role := fs.String("role", string(CoordinatorShareUse), "role: use or manage")
	list := fs.Bool("list", false, "list current sharing")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := requireShareFlagValues(fs, args); err != nil {
		return err
	}
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if err := shareLeaseID(fs, id, "usage: crabbox share --id <lease-id-or-slug> [--user <owner>|--org|--list]"); err != nil {
		return err
	}
	shareRole, err := parseCoordinatorShareRole(*role)
	if err != nil {
		return err
	}
	coord, err := shareCoordinator()
	if err != nil {
		return err
	}
	current, err := coord.LeaseShare(ctx, *id)
	if err != nil {
		return err
	}
	if *list || (len(users) == 0 && !*org) {
		return printCoordinatorShare(a.Stdout, current, *jsonOut)
	}
	if current.Users == nil {
		current.Users = map[string]CoordinatorShareRole{}
	}
	for _, user := range users {
		normalized := normalizeShareOwner(user)
		if normalized == "" {
			return Exit(2, "invalid empty --user")
		}
		current.Users[normalized] = shareRole
	}
	if *org {
		current.Org = shareRole
	}
	updated, err := coord.UpdateLeaseShare(ctx, *id, current)
	if err != nil {
		return err
	}
	return printCoordinatorShare(a.Stdout, updated, *jsonOut)
}

func (a App) unshare(ctx context.Context, args []string) error {
	fs := newFlagSet("unshare", a.Stderr)
	id := fs.String("id", "", "lease id or slug")
	var users stringListFlag
	fs.Var(&users, "user", "owner identity to remove; repeatable")
	org := fs.Bool("org", false, "remove org sharing")
	all := fs.Bool("all", false, "remove all sharing")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := requireShareFlagValues(fs, args); err != nil {
		return err
	}
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if err := shareLeaseID(fs, id, "usage: crabbox unshare --id <lease-id-or-slug> [--user <owner>|--org|--all]"); err != nil {
		return err
	}
	if len(users) == 0 && !*org && !*all {
		return Exit(2, "usage: crabbox unshare --id <lease-id-or-slug> [--user <owner>|--org|--all]")
	}
	coord, err := shareCoordinator()
	if err != nil {
		return err
	}
	var updated CoordinatorShare
	if *all {
		updated, err = coord.DeleteLeaseShare(ctx, *id, "", false)
	} else {
		updated, err = coord.LeaseShare(ctx, *id)
		if err == nil {
			if updated.Users == nil {
				updated.Users = map[string]CoordinatorShareRole{}
			}
			for _, user := range users {
				delete(updated.Users, normalizeShareOwner(user))
			}
			if *org {
				updated.Org = ""
			}
			updated, err = coord.UpdateLeaseShare(ctx, *id, updated)
		}
	}
	if err != nil {
		return err
	}
	return printCoordinatorShare(a.Stdout, updated, *jsonOut)
}

// shareLeaseID refuses extra positionals and a positional lease that differs from --id, so a sharing change never lands on a lease the caller did not mean.
func shareLeaseID(fs *flag.FlagSet, id *string, usage string) error {
	if fs.NArg() > 1 {
		return Exit(2, "%s", usage)
	}
	if *id != "" && fs.NArg() > 0 && fs.Arg(0) != *id {
		return Exit(2, "lease given twice: --id %s and %s; pass one", *id, fs.Arg(0))
	}
	setIDFromFirstArg(fs, id)
	if *id == "" {
		return Exit(2, "%s", usage)
	}
	return nil
}

// requireShareFlagValues checks only the flags after the positional lease, which the plain parser used to ignore: a value flag there without its own value would otherwise take the lease, another flag or --help as its value. Flags before the lease keep the plain parser's literal values (owner --json in the --id form), and other dash-prefixed values such as owner -build-bot still work.
func requireShareFlagValues(fs *flag.FlagSet, args []string) error {
	tail := argsAfterFirstPositional(fs, args)
	for i, arg := range tail {
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" || strings.Contains(arg, "=") {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if fs.Lookup(name) == nil || isBoolFlag(fs, name) {
			continue
		}
		if i+1 >= len(tail) || isShareFlagToken(fs, tail[i+1]) {
			return Exit(2, "flag needs an argument: -%s", name)
		}
	}
	return nil
}

// argsAfterFirstPositional returns what follows the first positional argument as the plain flag parser sees it, or nil when there is none or it follows --.
func argsAfterFirstPositional(fs *flag.FlagSet, args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return args[i+1:]
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.Contains(arg, "=") && !isBoolFlag(fs, name) {
			i++
		}
	}
	return nil
}

func isShareFlagToken(fs *flag.FlagSet, arg string) bool {
	switch arg {
	case "--", "-h", "-help", "--help":
		return true
	}
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return fs.Lookup(name) != nil
}

func shareCoordinator() (*CoordinatorClient, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	coord, ok, err := newCoordinatorClient(cfg)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, Exit(2, "share requires a configured coordinator")
	}
	return coord, nil
}

func parseCoordinatorShareRole(value string) (CoordinatorShareRole, error) {
	switch CoordinatorShareRole(strings.TrimSpace(value)) {
	case CoordinatorShareUse:
		return CoordinatorShareUse, nil
	case CoordinatorShareManage:
		return CoordinatorShareManage, nil
	default:
		return "", Exit(2, "share role must be use or manage")
	}
}

func normalizeShareOwner(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func printCoordinatorShare(out interface{ Write([]byte) (int, error) }, share CoordinatorShare, jsonOut bool) error {
	if jsonOut {
		return json.NewEncoder(out).Encode(map[string]any{"share": share})
	}
	if share.Org != "" {
		fmt.Fprintf(out, "org=%s\n", share.Org)
	} else {
		fmt.Fprintln(out, "org=off")
	}
	users := make([]string, 0, len(share.Users))
	for user := range share.Users {
		users = append(users, user)
	}
	sort.Strings(users)
	if len(users) == 0 {
		fmt.Fprintln(out, "users=none")
		return nil
	}
	for _, user := range users {
		fmt.Fprintf(out, "user=%s role=%s\n", user, share.Users[user])
	}
	return nil
}

func ensureOpenWebVNCPortalAccess(ctx context.Context, coord *CoordinatorClient, id string, openPortal bool, out interface{ Write([]byte) (int, error) }) error {
	if !openPortal {
		return nil
	}
	current, err := coord.LeaseShare(ctx, id)
	if err != nil {
		return err
	}
	if current.Org == CoordinatorShareUse || current.Org == CoordinatorShareManage {
		return nil
	}
	current.Org = CoordinatorShareUse
	if _, err := coord.UpdateLeaseShare(ctx, id, current); err != nil {
		var httpErr CoordinatorHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
			if out != nil {
				fmt.Fprintln(out, "portal share: skipped (lease manage access required)")
			}
			return nil
		}
		return err
	}
	if out != nil {
		fmt.Fprintln(out, "portal share: org=use")
	}
	return nil
}
