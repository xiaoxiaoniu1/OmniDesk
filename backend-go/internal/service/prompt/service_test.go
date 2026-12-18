package prompt

import (
	"context"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestSystemPromptVersioningActivationAndReset(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB)
	ctx := context.Background()

	// 1. 初始化校验：全部 12 个内置 PromptKey 均已生效并生成初始版本
	contents, revisions, err := svc.ActivePrompts(ctx)
	if err != nil {
		t.Fatalf("ActivePrompts failed: %v", err)
	}
	if len(contents) != 12 || len(revisions) != 12 {
		t.Fatalf("expected 12 built-in prompt keys, got contents=%d revisions=%d", len(contents), len(revisions))
	}

	defaults, err := svc.Defaults(ctx)
	if err != nil || len(defaults) != 12 {
		t.Fatalf("Defaults failed: len=%d err=%v", len(defaults), err)
	}
	for _, d := range defaults {
		if !d.MatchesDefault {
			t.Fatalf("expected %s to match default initially", d.Type)
		}
	}

	// 2. 新建草稿版本（默认未启用，不影响当前线上提示词）
	v2, err := svc.Create(ctx, string(KeyRagReply), "RAG 精简版 v2", "请严格按飞书官方知识库简明分点作答。", "admin_1")
	if err != nil {
		t.Fatalf("Create version failed: %v", err)
	}
	if v2.Enabled {
		t.Fatalf("expected newly created version to be disabled by default")
	}

	// 3. 激活 v2：同类型旧的“初始版本”必须先置为未启用，当前生效内容立即切换为 v2
	activated, err := svc.Activate(ctx, v2.ID, "admin_1")
	if err != nil {
		t.Fatalf("Activate failed: %v", err)
	}
	if !activated.Enabled {
		t.Fatalf("expected activated version to have Enabled=true")
	}

	versions, err := svc.List(ctx, string(KeyRagReply))
	if err != nil || len(versions) != 2 {
		t.Fatalf("List RAG_REPLY versions failed: len=%d err=%v", len(versions), err)
	}
	enabledCount := 0
	for _, v := range versions {
		if v.Enabled {
			enabledCount++
			if v.ID != v2.ID {
				t.Fatalf("expected only v2 enabled, found %s", v.ID)
			}
		}
	}
	if enabledCount != 1 {
		t.Fatalf("expected exactly 1 enabled version for RAG_REPLY, got %d", enabledCount)
	}

	curContent, _, err := svc.Current(ctx, KeyRagReply)
	if err != nil || curContent != "请严格按飞书官方知识库简明分点作答。" {
		t.Fatalf("expected active content updated to v2, got %q err=%v", curContent, err)
	}

	// 4. 正在启用中的版本禁止删除
	if err := svc.Delete(ctx, v2.ID, "admin_1"); err == nil {
		t.Fatalf("expected deleting active version to be rejected")
	}

	// 5. 停用 v2 -> 自动回退系统出厂默认模板，之后允许删除草稿 v2
	disabled, err := svc.Disable(ctx, v2.ID, "admin_1")
	if err != nil || disabled.Enabled {
		t.Fatalf("Disable failed: %+v err=%v", disabled, err)
	}
	if err := svc.Delete(ctx, v2.ID, "admin_1"); err != nil {
		t.Fatalf("Delete disabled version failed: %v", err)
	}

	// 6. 一键恢复出厂默认 -> 新建启用版本且 matchesDefault=true
	resetVer, err := svc.ResetToDefault(ctx, string(KeyRagReply), "admin_2")
	if err != nil || !resetVer.Enabled {
		t.Fatalf("ResetToDefault failed: %+v err=%v", resetVer, err)
	}
	afterDefaults, err := svc.Defaults(ctx)
	if err != nil {
		t.Fatalf("Defaults after reset failed: %v", err)
	}
	for _, d := range afterDefaults {
		if d.Type == string(KeyRagReply) && !d.MatchesDefault {
			t.Fatalf("expected RAG_REPLY to match default after ResetToDefault")
		}
	}
}
