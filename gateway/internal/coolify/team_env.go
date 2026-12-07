package coolify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Team shared environment variables. Coolify's team-level variables are
// injected into every resource, which is how a compose stack learns the
// internal IP of another server without Piso storing that value: the operator
// writes the variable at Coolify, the compose file references it by name, and
// only the name travels in the Piso connection config.
//
// The endpoints are list/create/patch/delete by integer id, so an upsert is
// two calls: list, find the key, then PATCH or POST. There is no single
// upsert call.

// TeamEnv is the non-secret shape of one team shared variable. Value is sent
// on create/update; a read may omit it (a shown-once variable is write-only),
// which is not an error.
type TeamEnv struct {
	ID          int    `json:"id,omitempty"`
	Key         string `json:"key"`
	Value       string `json:"value,omitempty"`
	IsLiteral   bool   `json:"is_literal,omitempty"`
	IsMultiline bool   `json:"is_multiline,omitempty"`
	IsShownOnce bool   `json:"is_shown_once,omitempty"`
	Comment     string `json:"comment,omitempty"`
}

type teamEnvWire struct {
	ID          int    `json:"id"`
	Key         string `json:"key"`
	Value       string `json:"value"`
	IsLiteral   bool   `json:"is_literal"`
	IsMultiline bool   `json:"is_multiline"`
	IsShownOnce bool   `json:"is_shown_once"`
	Comment     string `json:"comment"`
}

func (w teamEnvWire) view() TeamEnv {
	return TeamEnv{ID: w.ID, Key: w.Key, Value: w.Value, IsLiteral: w.IsLiteral, IsMultiline: w.IsMultiline, IsShownOnce: w.IsShownOnce, Comment: w.Comment}
}

// ListTeamEnvs reads the team's shared variables. The documented response is a
// bare array; some builds wrap it in a data field, so both shapes are accepted.
func ListTeamEnvs(ctx context.Context, client *http.Client, cfg Config, token string) ([]TeamEnv, error) {
	var raw json.RawMessage
	if err := call(ctx, client, cfg, token, http.MethodGet, "/team/envs", nil, &raw); err != nil {
		return nil, err
	}
	var wire []teamEnvWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		var wrapped struct {
			Data []teamEnvWire `json:"data"`
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return nil, &APIError{Method: http.MethodGet, Path: "/team/envs", Message: "response was not a list of team variables"}
		}
		wire = wrapped.Data
	}
	out := make([]TeamEnv, 0, len(wire))
	for _, w := range wire {
		out = append(out, w.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// CreateTeamEnv creates one team shared variable and returns its id.
func CreateTeamEnv(ctx context.Context, client *http.Client, cfg Config, token string, in TeamEnv) (TeamEnv, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return TeamEnv{}, fmt.Errorf("invalid team variable")
	}
	var wire teamEnvWire
	if err := callBody(ctx, client, cfg, token, http.MethodPost, "/team/envs", nil, body, &wire); err != nil {
		return TeamEnv{}, err
	}
	return wire.view(), nil
}

// UpdateTeamEnv replaces one team shared variable by integer id.
func UpdateTeamEnv(ctx context.Context, client *http.Client, cfg Config, token string, id int, in TeamEnv) error {
	if id <= 0 {
		return fmt.Errorf("invalid team variable id")
	}
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("invalid team variable")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/team/envs/"+strconv.Itoa(id), nil, body)
	return err
}

// DeleteTeamEnv removes one team shared variable by integer id. It is the only
// way to change a shown-once (locked) variable, which the API refuses to patch.
func DeleteTeamEnv(ctx context.Context, client *http.Client, cfg Config, token string, id int) error {
	if id <= 0 {
		return fmt.Errorf("invalid team variable id")
	}
	_, err := request(ctx, client, cfg, token, http.MethodDelete, "/team/envs/"+strconv.Itoa(id), nil, nil)
	return err
}

// UpsertTeamEnv sets the named team variable, creating it or updating it in
// place. updated reports which happened. The key is matched exactly; Coolify
// keys are case-sensitive.
func UpsertTeamEnv(ctx context.Context, client *http.Client, cfg Config, token, key string, in TeamEnv) (TeamEnv, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return TeamEnv{}, false, fmt.Errorf("team variable key is required")
	}
	existing, err := ListTeamEnvs(ctx, client, cfg, token)
	if err != nil {
		return TeamEnv{}, false, err
	}
	in.Key = key
	for _, env := range existing {
		if env.Key == key {
			if err := UpdateTeamEnv(ctx, client, cfg, token, env.ID, in); err != nil {
				return TeamEnv{}, true, err
			}
			in.ID = env.ID
			return in, true, nil
		}
	}
	created, err := CreateTeamEnv(ctx, client, cfg, token, in)
	return created, false, err
}
