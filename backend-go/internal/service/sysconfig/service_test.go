package sysconfig

import (
	"context"
	"strings"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestWelcomeAndDialogConfigPersistence(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB)
	ctx := context.Background()

	// 1. 默认状态校验
	if msg := svc.GetWelcomeMessage(ctx); msg != DefaultWelcomeMessage {
		t.Fatalf("expected default welcome message, got %q", msg)
	}
	agentH, humanH := svc.GetDialogTTLHours(ctx)
	if agentH != AgentDefaultHours || humanH != HumanDefaultHours {
		t.Fatalf("expected default dialog TTL 13/24, got %d/%d", agentH, humanH)
	}

	// 2. 自定义欢迎语保存与清空恢复默认
	custom := "  欢迎咨询飞书企业版专席客服！  "
	saved, err := svc.SaveWelcome(ctx, &custom, "admin_01")
	if err != nil {
		t.Fatalf("SaveWelcome failed: %v", err)
	}
	if saved.UsingDefault || saved.EffectiveWelcomeMessage != "欢迎咨询飞书企业版专席客服！" {
		t.Fatalf("unexpected saved welcome config: %+v", saved)
	}
	if svc.GetWelcomeMessage(ctx) != "欢迎咨询飞书企业版专席客服！" {
		t.Fatalf("expected updated effective welcome message")
	}

	// 超长欢迎语（>2000 字符）必须拦截
	tooLong := strings.Repeat("飞", MaxWelcomeLength+1)
	if _, err := svc.SaveWelcome(ctx, &tooLong, "admin_01"); err == nil {
		t.Fatalf("expected >2000 rune welcome message to be rejected")
	}

	// 空白保存恢复默认
	blank := "   "
	reset, err := svc.SaveWelcome(ctx, &blank, "admin_02")
	if err != nil {
		t.Fatalf("SaveWelcome reset failed: %v", err)
	}
	if !reset.UsingDefault || reset.WelcomeMessage != nil || reset.EffectiveWelcomeMessage != DefaultWelcomeMessage {
		t.Fatalf("expected welcome reset to default, got %+v", reset)
	}

	// 3. 对话生命周期配置保存、单侧留空恢复默认及边界拦截
	aHours, hHours := 8, 48
	dCfg, err := svc.SaveDialog(ctx, &aHours, &hHours, "admin_01")
	if err != nil {
		t.Fatalf("SaveDialog failed: %v", err)
	}
	if dCfg.AgentEffectiveHours != 8 || dCfg.HumanEffectiveHours != 48 {
		t.Fatalf("unexpected dialog config: %+v", dCfg)
	}

	// 智能助手侧传 nil 恢复默认 13，人工侧保持 36
	hHours2 := 36
	dCfg2, err := svc.SaveDialog(ctx, nil, &hHours2, "admin_01")
	if err != nil {
		t.Fatalf("SaveDialog partial reset failed: %v", err)
	}
	if dCfg2.AgentSessionTTLHours != nil || dCfg2.AgentEffectiveHours != 13 || dCfg2.HumanEffectiveHours != 36 {
		t.Fatalf("expected partial reset 13/36, got %+v", dCfg2)
	}

	// 非法小时数（0 或 >8760）拦截
	zero := 0
	over := MaxSessionHours + 1
	if _, err := svc.SaveDialog(ctx, &zero, nil, "admin_01"); err == nil {
		t.Fatalf("expected 0 hours to fail validation")
	}
	if _, err := svc.SaveDialog(ctx, nil, &over, "admin_01"); err == nil {
		t.Fatalf("expected >8760 hours to fail validation")
	}
}
