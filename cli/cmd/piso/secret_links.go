package main

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
)

type groupMember struct {
	WorkerID    string `json:"workerId"`
	GatewayID   string `json:"gatewayId"`
	WorkerLabel string `json:"workerLabel"`
	GatewayName string `json:"gatewayName"`
}
type secretGroup struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Members   []groupMember `json:"members"`
	SecretIDs []string      `json:"secretIds"`
}
type secretGroupsState struct {
	Groups  []secretGroup `json:"groups"`
	GroupID string        `json:"groupId"`
	Skipped bool          `json:"skipped"`
}

func newGroupID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
func groupOperation(body any) error {
	return gatewayAuthCall("POST", "/api/v1/secret-groups", body, nil)
}
func chooseSecretGroup(slug, selection string, revisit bool) error {
	explicit := selection != "" || revisit
	// Ordinary startup without coordinator/group availability remains usable;
	// it never converts an unavailable snapshot into a join or a remembered skip.
	var state secretGroupsState
	if err := gatewayAuthCall("GET", "/api/v1/secret-groups?worker="+url.QueryEscape(slug), nil, &state); err != nil {
		if explicit {
			return err
		}
		fmt.Fprintf(os.Stderr, "piso: secret groups unavailable; no membership changed: %v\n", err)
		return nil
	}
	if selection != "" {
		matches := []secretGroup{}
		for _, g := range state.Groups {
			if g.ID == selection {
				matches = []secretGroup{g}
				break
			}
			if g.Name == selection {
				matches = append(matches, g)
			}
		}
		if len(matches) != 1 {
			return fmt.Errorf("group %q is missing or ambiguous; use its stable ID", selection)
		}
		return groupOperation(map[string]string{"operation": "join", "worker": slug, "groupId": matches[0].ID})
	}
	if !revisit && (state.GroupID != "" || state.Skipped) {
		return nil
	}
	stat, err := os.Stdin.Stat()
	if err != nil {
		return err
	}
	if stat.Mode()&os.ModeCharDevice == 0 {
		if revisit {
			return fmt.Errorf("interactive input required; use --secret-group <name-or-id>")
		}
		return nil
	}
	sort.SliceStable(state.Groups, func(i, j int) bool { return state.Groups[i].Name == slug && state.Groups[j].Name != slug })
	fmt.Printf("\nChoose a secret group for %s:\n", slug)
	for i, g := range state.Groups {
		fmt.Printf("%d. %s (%d secrets, %d workers) [%s]\n", i+1, g.Name, len(g.SecretIDs), len(g.Members), g.ID)
	}
	fmt.Printf("%d. Create a new group\nJoining grants access to all current and future group secrets.\n", len(state.Groups)+1)
	reader := bufio.NewReader(os.Stdin)
	n, err := readGroupChoice(reader, os.Stdout, len(state.Groups)+1)
	if err != nil {
		return err
	}
	if n == 0 {
		if state.GroupID != "" {
			return nil
		}
		return groupOperation(map[string]string{"operation": "skip", "worker": slug})
	}
	groupID := ""
	if n == len(state.Groups)+1 {
		fmt.Fprint(os.Stdout, "New group name: ")
		name, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("group name required")
		}
		groupID, err = newGroupID()
		if err != nil {
			return err
		}
		if err := groupOperation(map[string]string{"operation": "create", "name": name, "groupId": groupID}); err != nil {
			return err
		}
	} else {
		groupID = state.Groups[n-1].ID
	}
	return groupOperation(map[string]string{"operation": "join", "worker": slug, "groupId": groupID})
}
func readGroupChoice(reader *bufio.Reader, w io.Writer, count int) (int, error) {
	for {
		fmt.Fprint(w, "Enter a number, or press Enter to continue without changing membership: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(line)
		if err == nil && n >= 1 && n <= count {
			return n, nil
		}
		fmt.Fprintf(w, "Enter 1–%d or press Enter.\n", count)
	}
}
