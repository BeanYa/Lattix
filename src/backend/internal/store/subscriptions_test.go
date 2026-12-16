package store

import (
	"context"
	"testing"
)

func TestSubscriptionSnapshotPublicationIsAtomic(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "snapshot", "00000000-0000-0000-0000-000000000001", "snapshot-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	formats := map[string]SubscriptionFile{}
	for _, format := range []string{"clash", "singbox", "quanx", "quanx-config", "links"} {
		formats[format] = SubscriptionFile{Format: format, ContentType: "text/plain", Content: []byte("first-" + format)}
	}
	first, err := st.PublishSubscriptionSnapshot(ctx, userID, "first", "source-1", formats, []SubscriptionRuleFile{{
		Name: "remote-1", Format: "mihomo", SourceSHA256: "rule-version", ContentType: "text/yaml", Content: []byte("payload: []\n"),
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision != 1 {
		t.Fatalf("revision = %d, want 1", first.Revision)
	}
	for format := range formats {
		file, err := st.PublishedSubscriptionFile(ctx, userID, format)
		if err != nil || file.Revision != 1 {
			t.Fatalf("published %s = revision %d, err %v", format, file.Revision, err)
		}
	}
	rule, err := st.SubscriptionRuleFile(ctx, userID, "rule-version", "mihomo", "remote-1")
	if err != nil || rule.Revision != 1 {
		t.Fatalf("rule revision = %d, err %v", rule.Revision, err)
	}

	_, err = st.PublishSubscriptionSnapshot(ctx, userID, "broken", "source-2", formats, []SubscriptionRuleFile{
		{Name: "duplicate", Format: "mihomo", SourceSHA256: "v2", ContentType: "text/yaml", Content: []byte("one")},
		{Name: "duplicate", Format: "mihomo", SourceSHA256: "v2", ContentType: "text/yaml", Content: []byte("two")},
	}, nil)
	if err == nil {
		t.Fatal("publication with duplicate rule unexpectedly succeeded")
	}
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if file.Revision != 1 || string(file.Content) != "first-clash" {
		t.Fatalf("published pointer changed after failed transaction: revision=%d content=%q", file.Revision, file.Content)
	}
}

func TestTemplateAndRuleCacheReplaceAtomically(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	template := SubscriptionTemplate{ID: "cache-test", Name: "cache", Kind: "portable", Origin: "local", Content: "v1", ContentSHA256: "sha-1"}
	rules := []SubscriptionTemplateRule{{TemplateID: template.ID, TemplateSHA256: "sha-1", Name: "one", SourceURL: "https://raw.githubusercontent.com/a/b/main/one.list", Content: []byte("DOMAIN,a.example"), ContentSHA256: "rule-1"}}
	if err := st.UpsertSubscriptionTemplateWithRules(ctx, template, rules, true); err != nil {
		t.Fatal(err)
	}
	template.Content, template.ContentSHA256 = "v2", "sha-2"
	duplicate := []SubscriptionTemplateRule{
		{TemplateID: template.ID, TemplateSHA256: "sha-2", Name: "same", SourceURL: "https://raw.githubusercontent.com/a/b/main/a.list", Content: []byte("a"), ContentSHA256: "a"},
		{TemplateID: template.ID, TemplateSHA256: "sha-2", Name: "same", SourceURL: "https://raw.githubusercontent.com/a/b/main/b.list", Content: []byte("b"), ContentSHA256: "b"},
	}
	if err := st.UpsertSubscriptionTemplateWithRules(ctx, template, duplicate, true); err == nil {
		t.Fatal("duplicate rule cache unexpectedly succeeded")
	}
	got, err := st.SubscriptionTemplateByID(ctx, template.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContentSHA256 != "sha-1" || got.Content != "v1" {
		t.Fatalf("template cache changed after failed transaction: %+v", got)
	}
	gotRules, err := st.SubscriptionTemplateRules(ctx, template.ID, "sha-1")
	if err != nil || len(gotRules) != 1 || gotRules[0].ContentSHA256 != "rule-1" {
		t.Fatalf("rule cache changed after failed transaction: %+v, err %v", gotRules, err)
	}
}

func TestSubscriptionContentAddressingDedupAndLegacyInlineRead(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userA, err := st.InsertUser(ctx, "a", "00000000-0000-0000-0000-0000000000a1", "token-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	userB, err := st.InsertUser(ctx, "b", "00000000-0000-0000-0000-0000000000b1", "token-b", nil)
	if err != nil {
		t.Fatal(err)
	}
	files := func(prefix string) map[string]SubscriptionFile {
		out := map[string]SubscriptionFile{}
		for _, format := range []string{"clash", "singbox", "quanx", "quanx-config", "links"} {
			out[format] = SubscriptionFile{Format: format, ContentType: "text/plain", Content: []byte(prefix + "-" + format)}
		}
		return out
	}
	ruleContent := []byte("DOMAIN-SUFFIX,shared.example\n")
	rules := []SubscriptionRuleFile{{
		Name: "shared", Format: "mihomo", SourceSHA256: "shared-rule-sha",
		ContentType: "text/yaml", Content: ruleContent,
	}}
	if _, err := st.PublishSubscriptionSnapshot(ctx, userA, "src", "sha-a", files("user-a"), rules, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishSubscriptionSnapshot(ctx, userB, "src", "sha-b", files("user-b"), rules, nil); err != nil {
		t.Fatal(err)
	}
	// 相同规则内容在两个用户的快照中只保存一份 blob，用户产物行通过 content_sha256 引用。
	var blobCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM subscription_content_blobs WHERE content = ?`, ruleContent).Scan(&blobCount); err != nil {
		t.Fatal(err)
	}
	if blobCount != 1 {
		t.Fatalf("shared rule content blobs = %d, want 1", blobCount)
	}
	var refs int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM subscription_rule_files WHERE content = X'' AND content_sha256 != ''`).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != 2 {
		t.Fatalf("content-addressed rule file rows = %d, want 2", refs)
	}
	var inlineBytes int
	if err := st.db.QueryRow(`SELECT COALESCE(SUM(LENGTH(content)), 0) FROM subscription_files WHERE content_sha256 != ''`).Scan(&inlineBytes); err != nil {
		t.Fatal(err)
	}
	if inlineBytes != 0 {
		t.Fatalf("content-addressed subscription file rows still store inline %d bytes", inlineBytes)
	}
	rule, err := st.SubscriptionRuleFile(ctx, userA, "shared-rule-sha", "mihomo", "shared")
	if err != nil || string(rule.Content) != string(ruleContent) {
		t.Fatalf("rule read from content blob = %q, err %v", rule.Content, err)
	}
	// 再次发布相同内容：blob 不重复写入，引用计数增加。
	totalBefore := countContentBlobs(t, st)
	if _, err := st.PublishSubscriptionSnapshot(ctx, userA, "src", "sha-a2", files("user-a"), rules, nil); err != nil {
		t.Fatal(err)
	}
	if totalAfter := countContentBlobs(t, st); totalAfter != totalBefore {
		t.Fatalf("blob count after republish = %d, want %d (deduplicated)", totalAfter, totalBefore)
	}

	// 旧版 inline content 行（content_sha256=''）升级后保持 100% 可读。
	userLegacy, err := st.InsertUser(ctx, "legacy", "00000000-0000-0000-0000-0000000000c1", "token-legacy", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.db.Exec(`INSERT INTO subscription_snapshots
		(user_id, revision, source_label, source_sha256, warnings) VALUES (?, 1, 'legacy', 'legacy-sha', '')`, userLegacy)
	if err != nil {
		t.Fatal(err)
	}
	legacySnapshot, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_files (snapshot_id, format, content_type, content)
		VALUES (?, 'clash', 'text/yaml', ?)`, legacySnapshot, []byte("legacy-clash")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_files (snapshot_id, format, content_type, content)
		VALUES (?, 'clash-pre', 'text/yaml', ?)`, legacySnapshot, []byte("legacy-pre")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_rule_files
		(snapshot_id, name, format, source_sha256, content_type, content)
		VALUES (?, 'legacy-rule', 'mihomo', 'legacy-rule-sha', 'text/yaml', ?)`,
		legacySnapshot, []byte("legacy-rule-content")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO published_subscription_snapshots (user_id, snapshot_id) VALUES (?, ?)`,
		userLegacy, legacySnapshot); err != nil {
		t.Fatal(err)
	}
	legacyFile, err := st.PublishedSubscriptionFile(ctx, userLegacy, "clash")
	if err != nil || string(legacyFile.Content) != "legacy-clash" {
		t.Fatalf("legacy inline file read = %q, err %v", legacyFile.Content, err)
	}
	legacyPre, err := st.PublishedSubscriptionFile(ctx, userLegacy, "clash-pre")
	if err != nil || string(legacyPre.Content) != "legacy-pre" {
		t.Fatalf("legacy inline -pre read = %q, err %v", legacyPre.Content, err)
	}
	legacyRule, err := st.SubscriptionRuleFile(ctx, userLegacy, "legacy-rule-sha", "mihomo", "legacy-rule")
	if err != nil || string(legacyRule.Content) != "legacy-rule-content" {
		t.Fatalf("legacy inline rule read = %q, err %v", legacyRule.Content, err)
	}
	// 新发布清理旧快照的遗留 <format>-pre 行，新快照只写正式格式。
	if _, err := st.PublishSubscriptionSnapshot(ctx, userLegacy, "src", "sha-legacy2", files("legacy-new"), rules, nil); err != nil {
		t.Fatal(err)
	}
	var legacyPreRows int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM subscription_files WHERE snapshot_id = ? AND format LIKE '%-pre'`,
		legacySnapshot).Scan(&legacyPreRows); err != nil {
		t.Fatal(err)
	}
	if legacyPreRows != 0 {
		t.Fatalf("legacy -pre rows after publish cleanup = %d, want 0", legacyPreRows)
	}
	if _, err := st.PublishedSubscriptionFile(ctx, userLegacy, "clash-pre"); err != ErrNotFound {
		t.Fatalf("missing -pre without renderer = %v, want ErrNotFound", err)
	}
	fresh, err := st.PublishedSubscriptionFile(ctx, userLegacy, "clash")
	if err != nil || string(fresh.Content) != "legacy-new-clash" {
		t.Fatalf("fresh content after publish = %q, err %v", fresh.Content, err)
	}
}

func TestPruneOrphanSubscriptionBlobsAndRuleArtifactCache(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	userID, err := st.InsertUser(ctx, "gc", "00000000-0000-0000-0000-0000000000d1", "token-gc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishSubscriptionSnapshot(ctx, userID, "src", "sha-gc", map[string]SubscriptionFile{
		"clash": {Format: "clash", ContentType: "text/yaml", Content: []byte("kept-content")},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO subscription_content_blobs (sha256, content, size_bytes)
		VALUES ('orphan-blob-sha', X'01', 1)`); err != nil {
		t.Fatal(err)
	}
	// 未被任何快照/模板规则引用的规则编译缓存条目在 GC 时一并淘汰。
	orphanArtifact := []byte("orphan-rule-artifact")
	if err := st.SaveSubscriptionRuleArtifacts(ctx, "orphan-source-sha", []SubscriptionRuleArtifact{{
		Format: "mihomo", ContentType: "text/yaml", Content: orphanArtifact,
	}}); err != nil {
		t.Fatal(err)
	}
	if cached, err := st.SubscriptionRuleArtifacts(ctx, "orphan-source-sha"); err != nil || len(cached) != 1 ||
		string(cached["mihomo"].Content) != string(orphanArtifact) {
		t.Fatalf("rule artifact cache read = %+v, err %v", cached, err)
	}
	// 被 subscription_template_rules 引用的缓存条目应保留。
	ruleContent := []byte("DOMAIN,kept.example\n")
	template := SubscriptionTemplate{ID: "tpl-gc", Name: "gc", Kind: "portable", Origin: "local", Content: "v1", ContentSHA256: "tpl-sha"}
	if err := st.UpsertSubscriptionTemplateWithRules(ctx, template, []SubscriptionTemplateRule{{
		TemplateID: template.ID, TemplateSHA256: template.ContentSHA256, Name: "kept",
		SourceURL: "https://raw.githubusercontent.com/a/b/main/kept.list", Content: ruleContent, ContentSHA256: "kept-source-sha",
	}}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSubscriptionRuleArtifacts(ctx, "kept-source-sha", []SubscriptionRuleArtifact{{
		Format: "mihomo", ContentType: "text/yaml", Content: []byte("kept-compiled"),
	}}); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.PruneOrphanSubscriptionBlobs(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if deleted < 2 {
		t.Fatalf("GC deleted = %d, want at least orphan blob + orphan rule artifact", deleted)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM subscription_content_blobs WHERE sha256 = 'orphan-blob-sha'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("orphan blob was not collected")
	}
	if cached, err := st.SubscriptionRuleArtifacts(ctx, "orphan-source-sha"); err != nil || len(cached) != 0 {
		t.Fatalf("orphan rule artifact cache not pruned: %+v, %v", cached, err)
	}
	if cached, err := st.SubscriptionRuleArtifacts(ctx, "kept-source-sha"); err != nil || len(cached) != 1 {
		t.Fatalf("referenced rule artifact cache was collected: %+v, %v", cached, err)
	}
	// 有效快照内容在 GC 后仍可读取。
	file, err := st.PublishedSubscriptionFile(ctx, userID, "clash")
	if err != nil || string(file.Content) != "kept-content" {
		t.Fatalf("published file after GC = %q, err %v", file.Content, err)
	}
}

func countContentBlobs(t *testing.T, st *Store) int {
	t.Helper()
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM subscription_content_blobs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
