package search

import (
	"context"
	"testing"
	"time"

	"github.com/FeiBaiKin/gocms/internal/content"
	"github.com/FeiBaiKin/gocms/internal/media"
	"github.com/FeiBaiKin/gocms/internal/migrate"
	"github.com/FeiBaiKin/gocms/internal/taxonomy"
	"github.com/FeiBaiKin/gocms/internal/testdb"
)

func TestTokenizeAndTSQuery(t *testing.T) {
	tokens := Tokenize("PostgreSQL 全文搜索 19.0！")
	wantTokens := []string{"postgresql", "全文", "文搜", "搜索", "19", "0"}
	if len(tokens) != len(wantTokens) {
		t.Fatalf("Tokenize 结果长度不符: got=%v want=%v", tokens, wantTokens)
	}
	for i := range wantTokens {
		if tokens[i] != wantTokens[i] {
			t.Fatalf("Tokenize[%d] = %q, want %q", i, tokens[i], wantTokens[i])
		}
	}

	if got := TSQuery("东京都 Go"); got != "('东京' <-> '京都') & 'go'" {
		t.Fatalf("短语 TSQuery 不符: %q", got)
	}
	if got := TSQuery("中"); got != "'中':*" {
		t.Fatalf("单字前缀 TSQuery 不符: %q", got)
	}
	if got := TSQuery("   !!!   "); got != "" {
		t.Fatalf("纯标点应返回空串，实际 %q", got)
	}
}

func TestStoreIndexAndSearch(t *testing.T) {
	db := testdb.OpenCore(t)
	ctx := context.Background()

	sources := []migrate.Source{
		{Name: "media", FS: media.New().Migrations()},
		{Name: "taxonomy", FS: taxonomy.New().Migrations()},
		{Name: "content", FS: content.New().Migrations()},
		{Name: "search", FS: New().Migrations()},
	}
	m, err := migrate.New(db.SQLDB(), sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	if upErr := m.Up(ctx); upErr != nil {
		t.Fatalf("迁移失败: %v", upErr)
	}

	var authorID int64
	if authorErr := db.NewRaw(`
INSERT INTO users (username, email, password_hash, display_name)
VALUES ('author', 'author@example.com', 'hash', 'Author')
RETURNING id`).Scan(ctx, &authorID); authorErr != nil {
		t.Fatalf("写入测试作者: %v", authorErr)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	insertPost := func(slug, title, excerpt, html, status, visibility string) int64 {
		t.Helper()
		var id int64
		insertErr := db.NewRaw(`
INSERT INTO posts (type, slug, title, excerpt, raw, raw_type, content, status, visibility, author_id, published_at, created_at, updated_at)
VALUES ('post', ?, ?, ?, ?, 'markdown', ?, ?, ?, ?, ?, ?, ?)
RETURNING id`,
			slug, title, excerpt, html, html, status, visibility, authorID, now, now, now,
		).Scan(ctx, &id)
		if insertErr != nil {
			t.Fatalf("写入测试文章 %s: %v", slug, insertErr)
		}
		return id
	}

	idTitleHit := insertPost("pg-guide", "PostgreSQL 东京都检索指南", "关于全文检索", "<p>这是一篇基础介绍。</p>", "published", "public")
	idBodyHit := insertPost("travel-note", "旅行随笔", "随记", "<p>京都的东京饭店以及 PostgreSQL 东京都说明。</p>", "published", "public")
	idMismatch := insertPost("kyoto-tokyo", "京都游记", "随记", "<p>京都的东京饭店很好吃。</p>", "published", "public")
	idDraft := insertPost("secret-draft", "东京都草稿", "", "<p>不应被公开搜索到。</p>", "draft", "public")

	store := NewStore(db.DB)
	stale, err := store.Stale(ctx, 10)
	if err != nil {
		t.Fatalf("查询 Stale: %v", err)
	}
	if len(stale) != 4 {
		t.Fatalf("待索引数应为 4，实际 %d", len(stale))
	}
	for i := range stale {
		if idxErr := store.Index(ctx, &stale[i]); idxErr != nil {
			t.Fatalf("建索引失败: %v", idxErr)
		}
	}

	stats, err := store.Stats(ctx)
	if err != nil {
		t.Fatalf("读取 Stats: %v", err)
	}
	if stats.Total != 4 || stats.Indexed != 4 || stats.Pending != 0 {
		t.Fatalf("Stats 不符: %+v", stats)
	}

	// 短语检索「东京都」：应命中 idTitleHit（标题权重大排第一）与 idBodyHit，不命中 idMismatch 与 idDraft
	hits, total, err := store.Search(ctx, TSQuery("东京都"), nil, 10, 0)
	if err != nil {
		t.Fatalf("搜索东京都失败: %v", err)
	}
	if total != 2 || len(hits) != 2 {
		t.Fatalf("东京都应命中 2 条，实际 total=%d hits=%+v", total, hits)
	}
	if hits[0].ID != idTitleHit || hits[1].ID != idBodyHit {
		t.Fatalf("排序不符：期望 [%d, %d]，实际 [%d, %d]", idTitleHit, idBodyHit, hits[0].ID, hits[1].ID)
	}
	_ = idMismatch
	_ = idDraft

	// 单字前缀检索「京」
	hitsSingle, totalSingle, err := store.Search(ctx, TSQuery("京"), []string{"post"}, 10, 0)
	if err != nil {
		t.Fatalf("单字搜索失败: %v", err)
	}
	if totalSingle != 3 || len(hitsSingle) != 3 {
		t.Fatalf("单字京应命中 3 篇公开文章，实际 %d", totalSingle)
	}

	pending, err := store.MarkAllStale(ctx)
	if err != nil || pending != 4 {
		t.Fatalf("MarkAllStale 应返回 4，实际 %d, err=%v", pending, err)
	}
}
