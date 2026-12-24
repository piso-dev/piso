package umami

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGetValuesRowsAndRealtime(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/values"):
			if got := r.URL.Query().Get("type"); got != "path" {
				t.Errorf("type = %q", got)
			}
			return jsonReply(200, `[{"value":"/a"},{"value":"/b"}]`)(r)
		case strings.HasSuffix(r.URL.Path, "/events"):
			return jsonReply(200, `[{"eventName":"signup"}]`)(r)
		case strings.HasSuffix(r.URL.Path, "/sessions"):
			return jsonReply(200, `[{"id":"s1"}]`)(r)
		case strings.HasPrefix(r.URL.Path, "/api/realtime/"):
			return jsonReply(200, `{"visitors":3,"events":[]}`)(r)
		}
		return jsonReply(404, `{}`)(r)
	})}
	cfg := testConfig(t)
	ctx := context.Background()

	values, err := GetValues(ctx, client, cfg, "k", websiteID, "path", Range{Period: "24h"}, 0)
	if err != nil || len(values) != 2 || values[0].Value != "/a" {
		t.Fatalf("values=%v err=%v", values, err)
	}
	events, err := GetEvents(ctx, client, cfg, "k", websiteID, Range{Period: "24h"}, 10)
	if err != nil || len(events) != 1 || events[0]["eventName"] != "signup" {
		t.Fatalf("events=%v err=%v", events, err)
	}
	sessions, err := GetSessions(ctx, client, cfg, "k", websiteID, Range{Period: "24h"}, 10)
	if err != nil || len(sessions) != 1 || sessions[0]["id"] != "s1" {
		t.Fatalf("sessions=%v err=%v", sessions, err)
	}
	realtime, err := GetRealtime(ctx, client, cfg, "k", websiteID, "")
	if err != nil || !strings.Contains(string(realtime), `"visitors":3`) {
		t.Fatalf("realtime=%s err=%v", realtime, err)
	}
}

func TestListLinksHandlesEnvelopeAndArray(t *testing.T) {
	reply := `{"count":1,"data":[{"id":"` + websiteID + `","name":"N","url":"https://x","slug":"abcdefgh"}]}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/links" {
			t.Errorf("path = %q", r.URL.Path)
		}
		return jsonReply(200, reply)(r)
	})}
	list, err := ListLinks(context.Background(), client, testConfig(t), "k", LinkQuery{Search: "x"})
	if err != nil || list.Count != 1 || list.Data[0].Slug != "abcdefgh" {
		t.Fatalf("list=%+v err=%v", list, err)
	}

	arrayClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonReply(200, `[{"id":"`+websiteID+`","slug":"abcdefgh","url":"https://x","name":"N"}]`)(r)
	})}
	list, err = ListLinks(context.Background(), arrayClient, testConfig(t), "k", LinkQuery{})
	if err != nil || len(list.Data) != 1 || list.Count != 1 {
		t.Fatalf("array list=%+v err=%v", list, err)
	}
}

func TestCreateAndUpdateLink(t *testing.T) {
	var body map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		json.NewDecoder(r.Body).Decode(&body)
		return jsonReply(200, `{"id":"`+websiteID+`","name":"N","url":"https://x","slug":"abcdefgh"}`)(r)
	})}
	cfg := testConfig(t)
	if _, err := CreateLink(context.Background(), client, cfg, "k", LinkInput{ID: websiteID, Name: "N", URL: "https://x", Slug: "abcdefgh"}); err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	if body["id"] != websiteID || body["slug"] != "abcdefgh" {
		t.Fatalf("create body = %v", body)
	}
	body = nil
	if _, err := UpdateLink(context.Background(), client, cfg, "k", websiteID, LinkUpdate{Name: "M"}); err != nil {
		t.Fatalf("UpdateLink: %v", err)
	}
	if body["name"] != "M" || len(body) != 1 {
		t.Fatalf("update body = %v", body)
	}
}

func TestDeleteLinkNotFound(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s", r.Method)
		}
		return jsonReply(404, `{"message":"not found"}`)(r)
	})}
	err := DeleteLink(context.Background(), client, testConfig(t), "k", websiteID)
	if !IsNotFound(err) {
		t.Fatalf("expected not-found, got %v", err)
	}
}

func TestGetLinkChartsAndShare(t *testing.T) {
	var ids, shareBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/shares") {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			shareBody, _ = body["name"].(string)
			return jsonReply(200, `{"id":"s1","slug":"pubslug","name":"Share"}`)(r)
		}
		ids = r.URL.Query().Get("ids")
		return jsonReply(200, `{"data":[]}`)(r)
	})}
	cfg := testConfig(t)
	if _, err := GetLinkCharts(context.Background(), client, cfg, "k", []string{websiteID}, 0, 0); err != nil {
		t.Fatalf("GetLinkCharts: %v", err)
	}
	if ids != websiteID {
		t.Fatalf("ids = %q", ids)
	}
	share, err := CreateLinkShare(context.Background(), client, cfg, "k", websiteID, "Share")
	if err != nil || share.Slug != "pubslug" || shareBody != "Share" {
		t.Fatalf("share=%+v body=%q err=%v", share, shareBody, err)
	}
}
