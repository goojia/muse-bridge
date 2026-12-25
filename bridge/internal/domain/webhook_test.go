package domain

import (
	"context"
	"errors"
	"testing"

	"muse-bridge/internal/tg"
)

type fakeWebhookClient struct {
	infoURL  string
	infoErr  error
	setErr   error
	setCalls []string
}

func (f *fakeWebhookClient) GetWebhookInfo(ctx context.Context) (*tg.WebhookInfo, error) {
	if f.infoErr != nil {
		return nil, f.infoErr
	}
	return &tg.WebhookInfo{URL: f.infoURL}, nil
}

func (f *fakeWebhookClient) SetWebhook(ctx context.Context, publicURL, secret string) error {
	f.setCalls = append(f.setCalls, publicURL)
	return f.setErr
}

func TestEnsureWebhookSkipsWhenURLMatches(t *testing.T) {
	f := &fakeWebhookClient{infoURL: "https://wfr.example.com/tg/abc"}
	changed, err := ensureWebhook(context.Background(), f, "https://wfr.example.com/tg/abc", "s")
	if err != nil || changed || len(f.setCalls) != 0 {
		t.Fatalf("changed=%v err=%v setCalls=%v", changed, err, f.setCalls)
	}
}

func TestEnsureWebhookResetsWhenDomainChanged(t *testing.T) {
	f := &fakeWebhookClient{infoURL: "https://gfr.example.com/tg/abc"}
	changed, err := ensureWebhook(context.Background(), f, "https://wfr.example.com/tg/abc", "s")
	if err != nil || !changed || len(f.setCalls) != 1 || f.setCalls[0] != "https://wfr.example.com/tg/abc" {
		t.Fatalf("changed=%v err=%v setCalls=%v", changed, err, f.setCalls)
	}
}

func TestEnsureWebhookSetsWhenInfoFails(t *testing.T) {
	f := &fakeWebhookClient{infoErr: errors.New("telegram unreachable")}
	changed, err := ensureWebhook(context.Background(), f, "https://wfr.example.com/tg/abc", "s")
	if err != nil || !changed || len(f.setCalls) != 1 {
		t.Fatalf("changed=%v err=%v setCalls=%v", changed, err, f.setCalls)
	}
}

func TestEnsureWebhookReportsSetFailure(t *testing.T) {
	f := &fakeWebhookClient{infoURL: "", setErr: errors.New("bad webhook")}
	changed, err := ensureWebhook(context.Background(), f, "https://wfr.example.com/tg/abc", "s")
	if err == nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}
