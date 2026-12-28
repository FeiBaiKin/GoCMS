package main

import (
	"context"
	"testing"
	"time"

	"github.com/FeiBaiKin/gocms/internal/app"
	"github.com/FeiBaiKin/gocms/internal/config"
	"github.com/FeiBaiKin/gocms/internal/database"
	"github.com/FeiBaiKin/gocms/internal/install"
	"github.com/FeiBaiKin/gocms/internal/migrate"
	"github.com/FeiBaiKin/gocms/internal/testdb"
)

// TestInstallProbeAndMigrationRoundTrip 验证安装向导数据库探针、全部 21 个迁移的 Up / Down 可逆性以及 timestamptz 往返一致性。
func TestInstallProbeAndMigrationRoundTrip(t *testing.T) {
	dsn := testdb.DSN(t)
	ctx := context.Background()

	// 1. 空库探针：应能读出 PG 版本与 UTF8 编码，且 ExistingUsers == -1
	svc := install.New(install.Options{Config: config.Default(), DataDir: t.TempDir()})
	info, err := svc.TestDatabase(ctx, install.DatabaseInput{DSN: dsn})
	if err != nil {
		t.Fatalf("测试空库连接失败: %v", err)
	}
	if info.ServerVersion == "" || info.Database == "" || info.Encoding == "" || info.ExistingUsers != -1 {
		t.Fatalf("空库探针结果不对: %+v", info)
	}

	// 2. 全量 Up 后逆序 Down 再 Up，验证所有迁移脚本在 PG 上语法与依赖无误
	cfg := config.Default()
	cfg.Database.DSN = dsn
	db, err := database.Open(ctx, cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	application := app.New(&app.Options{Config: cfg, DB: db})
	if regErr := application.Register(modules()...); regErr != nil {
		t.Fatal(regErr)
	}
	sources := migrationSources(application)
	migrator, err := migrate.New(db.SQLDB(), sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	if upErr := migrator.Up(ctx); upErr != nil {
		t.Fatalf("首次 Up 失败: %v", upErr)
	}

	// 校验 21 个迁移全部处于最新状态
	statuses, err := migrator.Status(ctx)
	if err != nil {
		t.Fatalf("读取迁移状态失败: %v", err)
	}
	if len(statuses) != 21 {
		t.Fatalf("迁移总数应为 21，实际 %d", len(statuses))
	}
	for _, st := range statuses {
		if !st.Applied {
			t.Fatalf("迁移 %s(%d) 未应用: %+v", st.Source, st.Version, st)
		}
	}

	// 校验 timestamptz 在任意服务端时区下的绝对时刻往返一致
	wantTime := time.Date(2026, 12, 29, 1, 2, 3, 456000000, time.UTC)
	if _, execErr := db.NewRaw(`INSERT INTO job_runs (name, last_run_at) VALUES (?, ?)`, "tz_probe", wantTime).Exec(ctx); execErr != nil {
		t.Fatalf("写入 timestamptz 探测行失败: %v", execErr)
	}
	var gotTime time.Time
	if scanErr := db.NewRaw(`SELECT last_run_at FROM job_runs WHERE name = ?`, "tz_probe").Scan(ctx, &gotTime); scanErr != nil {
		t.Fatalf("读取 timestamptz 探测行失败: %v", scanErr)
	}
	if !gotTime.Equal(wantTime) {
		t.Fatalf("timestamptz 往返不一致: got=%v want=%v", gotTime, wantTime)
	}

	// 迁移后再次探针：users 表已存在，ExistingUsers 应为 0
	infoAfter, err := svc.TestDatabase(ctx, install.DatabaseInput{DSN: dsn})
	if err != nil || infoAfter.ExistingUsers != 0 {
		t.Fatalf("迁移后探针结果不对: %+v, %v", infoAfter, err)
	}

	// 逆序回滚全部迁移
	for i := len(sources) - 1; i >= 0; i-- {
		src := sources[i].Name
		for {
			v, verErr := migrator.Version(ctx, src)
			if verErr != nil {
				t.Fatalf("读取 %s 版本: %v", src, verErr)
			}
			if v == 0 {
				break
			}
			if downErr := migrator.Down(ctx, src); downErr != nil {
				t.Fatalf("回滚 %s（当前版本 %d）失败: %v", src, v, downErr)
			}
		}
	}

	// 再次全量 Up 确认干净可重入
	if upErr := migrator.Up(ctx); upErr != nil {
		t.Fatalf("回滚后重新 Up 失败: %v", upErr)
	}
}
