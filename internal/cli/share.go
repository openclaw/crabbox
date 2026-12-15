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
	if err := parseShareArgs(fs, id, args, "usage: crabbox share --id <lease-id-or-slug> [--user <owner>|--org|--list]"); err != nil {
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
	if err := parseShareArgs(fs, id, args, "usage: crabbox unshare --id <lease-id-or-slug> [--user <owner>|--org|--all]"); err != nil {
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

// parseShareArgs parses the flags-first form (the documented --id form) exactly as the plain parser always did, and reads flags after the lease only when the lease comes first. There it refuses a value flag without its own value, extra positionals, and any --id that names another lease, so a sharing change never lands on a lease the caller did not mean.
func parseShareArgs(fs *flag.FlagSet, id *string, args []string, usage string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if err := parseFlags(fs, args); err != nil {
			return err
		}
		setIDFromFirstArg(fs, id)
	} else {
		lease, rest := args[0], args[1:]
		if err := requireShareFlagValues(fs, rest); err != nil {
			return err
		}
		if err := parseInterspersedFlags(fs, rest); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return Exit(2, "%s", usage)
		}
		for _, value := range shareFlagValues(fs, rest, "id") {
			if value != lease {
				return Exit(2, "lease given twice: --id %s and %s; pass one", value, lease)
			}
		}
		*id = lease
	}
	if *id == "" {
		return Exit(2, "%s", usage)
	}
	return nil
}

// requireShareFlagValues rejects a value flag without its own value, so after reordering it never takes another flag, -- or a help token as its value; other dash-prefixed values such as owner -build-bot still work.
func requireShareFlagValues(fs *flag.FlagSet, args []string) error {
	for i, arg := range args {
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
		if i+1 >= len(args) || isShareFlagToken(fs, args[i+1]) {
			return Exit(2, "flag needs an argument: -%s", name)
		}
	}
	return nil
}

// shareFlagValues returns every value given for the named flag, pairing tokens as reorderInterspersedFlags does; the parser itself keeps only the last one.
func shareFlagValues(fs *flag.FlagSet, args []string, flagName string) []string {
	var values []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !hasValue && !isBoolFlag(fs, name) && i+1 < len(args) {
			i++
			value = args[i]
		}
		if name == flagName {
			values = append(values, value)
		}
	}
	return values
}

func isShareFlagToken(fs *flag.FlagSet, arg string) bool {
	if arg == "--" {
		return true
	}
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return name == "h" || name == "help" || fs.Lookup(name) != nil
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
