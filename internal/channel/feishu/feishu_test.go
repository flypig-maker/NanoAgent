package feishu

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"nanoagent/internal/channel"
)

func strPtr(s string) *string { return &s }

func makeTextEvent(msgID, chatID, openID, chatType, msgType, senderType, content string) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderType: strPtr(senderType),
				SenderId:   &larkim.UserId{OpenId: strPtr(openID)},
			},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(msgID),
				ChatId:      strPtr(chatID),
				ChatType:    strPtr(chatType),
				MessageType: strPtr(msgType),
				Content:     strPtr(content),
			},
		},
	}
}

func TestHandleEventAndDedup(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	ctx := context.Background()

	if err := c.handleEvent(ctx, makeTextEvent("m1", "oc_1", "ou_1", "p2p", "text", "user", `{"text":"你好"}`)); err != nil {
		t.Fatalf("handleEvent valid: %v", err)
	}
	_ = c.handleEvent(ctx, makeTextEvent("m1", "oc_1", "ou_1", "p2p", "text", "user", `{"text":"你好"}`))
	_ = c.handleEvent(ctx, makeTextEvent("m2", "oc_g", "ou_1", "group", "text", "user", `{"text":"群里"}`))
	_ = c.handleEvent(ctx, makeTextEvent("m3", "oc_1", "ou_1", "p2p", "image", "user", `{}`))
	_ = c.handleEvent(ctx, makeTextEvent("m4", "oc_1", "ou_b", "p2p", "text", "app", `{"text":"bot"}`))
	_ = c.handleEvent(ctx, makeTextEvent("m5", "oc_1", "ou_1", "p2p", "text", "user", `{"text":"   "}`))
	_ = c.handleEvent(ctx, makeTextEvent("m6", "oc_1", "ou_1", "p2p", "text", "user", `{"text":"列目录"}`))

	msgs, err := c.Fetch(ctx, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 valid deduplicated messages, got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].ChatID != "oc_1" || msgs[0].UserID != "ou_1" || msgs[0].Text != "你好" {
		t.Fatalf("unexpected first message: %+v", msgs[0])
	}
	if msgs[1].Text != "列目录" {
		t.Fatalf("unexpected second message: %+v", msgs[1])
	}
}

func TestPollPendingAndTimeout(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	ctx := context.Background()

	got, err := c.Fetch(ctx, 60*time.Millisecond)
	if err != nil || len(got) != 0 {
		t.Fatalf("expected empty timeout result, got %+v, err=%v", got, err)
	}

	c.inbox <- channel.Message{ChatID: "oc_1", UserID: "ou_1", Text: "inbox"}
	c.PushPending(channel.Message{ChatID: "oc_1", UserID: "ou_1", Text: "pending"})

	p1, err := c.Poll(ctx, 100*time.Millisecond)
	if err != nil || len(p1) != 1 || p1[0].Text != "pending" {
		t.Fatalf("expected pending message first, got %+v, err=%v", p1, err)
	}
	p2, err := c.Poll(ctx, 100*time.Millisecond)
	if err != nil || len(p2) != 1 || p2[0].Text != "inbox" {
		t.Fatalf("expected inbox message second, got %+v, err=%v", p2, err)
	}
}

func TestSendChunkingAndJSON(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	var sent []struct {
		chatID  string
		payload string
	}
	c.sendFn = func(ctx context.Context, chatID, contentJSON string) error {
		sent = append(sent, struct {
			chatID  string
			payload string
		}{chatID: chatID, payload: contentJSON})
		return nil
	}

	special := "第一行\n带\"引号\"和\\反斜杠\\"
	if err := c.Send(context.Background(), "oc_1", special); err != nil {
		t.Fatalf("Send special: %v", err)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(sent[0].payload), &decoded); err != nil {
		t.Fatalf("invalid JSON payload %q: %v", sent[0].payload, err)
	}
	if decoded["text"] != special || sent[0].chatID != "oc_1" {
		t.Fatalf("unexpected decoded payload: %+v", decoded)
	}

	sent = nil
	if err := c.Send(context.Background(), "oc_1", ""); err != nil {
		t.Fatalf("Send empty: %v", err)
	}
	decoded = nil
	_ = json.Unmarshal([]byte(sent[0].payload), &decoded)
	if decoded["text"] != "（空回复）" {
		t.Fatalf("expected empty fallback, got %+v", decoded)
	}

	sent = nil
	longText := strings.Repeat("飞", MaxLen+10)
	if err := c.Send(context.Background(), "oc_1", longText); err != nil {
		t.Fatalf("Send long: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(sent))
	}
	var combined strings.Builder
	for _, item := range sent {
		var part map[string]string
		if err := json.Unmarshal([]byte(item.payload), &part); err != nil {
			t.Fatalf("invalid chunk JSON: %v", err)
		}
		combined.WriteString(part["text"])
	}
	if combined.String() != longText {
		t.Fatalf("reassembled chunked text does not match original")
	}
}

func makeCardActionEvent(confirmID, answer, operatorOpenID string) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: operatorOpenID},
			Action: &callback.CallBackAction{
				Value: map[string]any{
					"confirm_id": confirmID,
					"answer":     answer,
				},
			},
		},
	}
}

func TestRequestConfirmByCardButton(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	cardReady := make(chan string, 1)
	c.sendCardFn = func(ctx context.Context, chatID, cardJSON string) error {
		cardReady <- cardJSON
		return nil
	}

	resCh := make(chan channel.ConfirmResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := c.RequestConfirm(context.Background(), channel.ConfirmRequest{
			ID:           "cid-1",
			ChatID:       "oc_1",
			UserID:       "ou_owner",
			ToolName:     "write_file",
			Rendered:     "路径：a.go\nfmt.Println(\"hi\")",
			Rememberable: true,
			Timeout:      3 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		resCh <- res
	}()

	cardJSON := <-cardReady
	if !strings.Contains(cardJSON, "允许执行") || !strings.Contains(cardJSON, "本会话一直允许") || !strings.Contains(cardJSON, "拒绝") {
		t.Fatalf("unexpected confirm card JSON: %s", cardJSON)
	}

	cbResp, err := c.handleCardAction(context.Background(), makeCardActionEvent("cid-1", "a", "ou_owner"))
	if err != nil {
		t.Fatalf("handleCardAction: %v", err)
	}
	if cbResp.Card == nil || cbResp.Toast == nil || cbResp.Toast.Type != "success" {
		t.Fatalf("expected resolved card and success toast, got %+v", cbResp)
	}

	select {
	case err := <-errCh:
		t.Fatalf("RequestConfirm error: %v", err)
	case res := <-resCh:
		if res.Answer != "a" {
			t.Fatalf("expected answer 'a', got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for RequestConfirm result")
	}

	// 重复点击应提示已处理
	dupResp, err := c.handleCardAction(context.Background(), makeCardActionEvent("cid-1", "y", "ou_owner"))
	if err != nil || dupResp.Toast == nil || dupResp.Toast.Type != "info" {
		t.Fatalf("expected info toast on duplicate click, got %+v err=%v", dupResp, err)
	}
}

func TestRequestConfirmCardRejectsWrongOperator(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	cardReady := make(chan struct{}, 1)
	c.sendCardFn = func(ctx context.Context, chatID, cardJSON string) error {
		cardReady <- struct{}{}
		return nil
	}

	resCh := make(chan channel.ConfirmResult, 1)
	go func() {
		res, _ := c.RequestConfirm(context.Background(), channel.ConfirmRequest{
			ID:       "cid-2",
			ChatID:   "oc_1",
			UserID:   "ou_owner",
			ToolName: "run_shell",
			Rendered: "$ ls",
			Timeout:  3 * time.Second,
		})
		resCh <- res
	}()
	<-cardReady

	// 非发起人点击应被拒绝，审批继续挂起
	badResp, err := c.handleCardAction(context.Background(), makeCardActionEvent("cid-2", "y", "ou_stranger"))
	if err != nil || badResp.Toast == nil || badResp.Toast.Type != "warning" {
		t.Fatalf("expected warning toast for wrong operator, got %+v err=%v", badResp, err)
	}
	// 发起人点击拒绝正常结束
	okResp, err := c.handleCardAction(context.Background(), makeCardActionEvent("cid-2", "n", "ou_owner"))
	if err != nil || okResp.Card == nil {
		t.Fatalf("expected owner rejection accepted, got %+v err=%v", okResp, err)
	}
	res := <-resCh
	if res.Answer != "n" {
		t.Fatalf("expected answer 'n', got %+v", res)
	}
}

func TestRequestConfirmFallbackTextReply(t *testing.T) {
	c := New("cli_test", "secret_test", func(string) {})
	c.sendCardFn = func(ctx context.Context, chatID, cardJSON string) error {
		// 模拟用户在卡片发出后直接回复无关消息 + 拒绝理由文字
		c.inbox <- channel.Message{ChatID: "oc_1", UserID: "ou_owner", Text: "稍等一下"}
		c.inbox <- channel.Message{ChatID: "oc_1", UserID: "ou_owner", Text: "n 先别运行"}
		return nil
	}
	res, err := c.RequestConfirm(context.Background(), channel.ConfirmRequest{
		ID:       "cid-3",
		ChatID:   "oc_1",
		UserID:   "ou_owner",
		ToolName: "run_shell",
		Rendered: "$ go test",
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("RequestConfirm fallback: %v", err)
	}
	if res.Answer != "n" || res.Note != "先别运行" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
	if len(c.pending) != 1 || c.pending[0].Text != "稍等一下" {
		t.Fatalf("expected unrelated message buffered, got %+v", c.pending)
	}
}
