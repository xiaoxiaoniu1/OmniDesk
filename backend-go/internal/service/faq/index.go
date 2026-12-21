package faq

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultIndexName = "faq"
	rebuildLockKey   = "faq:index:rebuild:lock"
)

func (s *Service) ensureSnapshot(ctx context.Context) *faqengine.Snapshot {
	if snap := s.engine.Current(); snap != nil {
		return snap
	}
	if s.lifetime.Err() == nil {
		_ = s.RefreshIndexIfChanged(ctx, false)
	}
	return s.engine.Current()
}

type refreshMode int

const (
	pollIndex refreshMode = iota
	afterCommit
	forceRebuild
)

// RefreshIndexIfChanged 仅串行化重建。等待者可取消，读请求继续使用上一版快照。
func (s *Service) RefreshIndexIfChanged(ctx context.Context, force bool) error {
	if force {
		return s.refresh(ctx, forceRebuild)
	}
	return s.refresh(ctx, pollIndex)
}

func (s *Service) refresh(ctx context.Context, mode refreshMode) error {
	if s.db == nil {
		return nil
	}
	select {
	case s.refreshGate <- struct{}{}:
		defer func() { <-s.refreshGate }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.lifetime.Done():
		return context.Canceled
	}
	s.workMu.RLock()
	defer s.workMu.RUnlock()
	if err := s.lifetime.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	defer cancel()

	db := s.db.WithContext(ctx)
	current := s.engine.Current()
	var state model.FAQIndexState
	err := db.Select("version").Where("index_name = ?", defaultIndexName).Take(&state).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		// 在读事务之外幂等建行，避免多个冷启动实例同时升级空区间的共享锁。
		initial := model.FAQIndexState{IndexName: defaultIndexName, Version: 1, Status: "READY"}
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&initial).Error; err != nil {
			return err
		}
	case err != nil:
		return err
	case mode != forceRebuild && current != nil && current.Version() == state.Version:
		return nil
	}

	// 冷启动每个实例均需自己的快照。巡检可等下一轮，本地已提交的变更必须及时可见。
	var lease *redislock.Lease
	if current != nil && s.rdb != nil {
		l, err := s.locks.Acquire(ctx, rebuildLockKey, redislock.NewOwner(), redislock.Options{Lease: 30 * time.Second, Watchdog: true})
		if errors.Is(err, redislock.ErrNotAcquired) && mode == pollIndex {
			return nil
		}
		if err == nil {
			lease = l
			defer func() {
				release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = lease.Release(release)
			}()
		}
	}

	version, docs, err := loadDocuments(db)
	if err != nil {
		return err
	}
	snap, err := s.engine.BuildAndSwap(ctx, version, docs, s.cfg.SemanticEnabled)
	if err != nil {
		return err
	}
	s.l1.Purge()
	// 构建期间可能有新的提交，旧版本不能覆盖新版本的完成信息。
	if lease == nil || lease.Held(ctx) == nil {
		if err := db.Model(&model.FAQIndexState{}).
			Where("index_name = ? AND version = ?", defaultIndexName, version).
			Updates(map[string]any{"doc_count": snap.Size(), "built_at": time.Now(), "status": "READY"}).Error; err != nil {
			return err
		}
	}
	logger.L().Info("faq memory index swapped", zap.Int64("version", version), zap.Int("docCount", snap.Size()))
	return nil
}

// 版本、标准问和同义问在一个读事务中取得。构建索引和请求向量均在事务外进行。
func loadDocuments(db *gorm.DB) (int64, []faqengine.DocItem, error) {
	var state model.FAQIndexState
	var itemRows []model.FAQItem
	var variantRows []model.FAQVariant
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("version").
			Where("index_name = ?", defaultIndexName).Take(&state).Error; err != nil {
			return err
		}
		if err := tx.Select("faq_id, product, module, question, question_norm, answer_short, answer_detail, keywords, source_url, source_article, priority").
			Where("status = ?", "ENABLED").Order("id ASC").Find(&itemRows).Error; err != nil {
			return err
		}
		return tx.Select("variant_id, faq_id, question, question_norm, variant_type, weight").
			Where("status = ? OR status = ''", "ENABLED").Order("id ASC").Find(&variantRows).Error
	})
	if err != nil {
		return 0, nil, err
	}
	variantsByFAQ := make(map[string][]faqengine.VariantDoc, len(itemRows))
	for _, vr := range variantRows {
		variantsByFAQ[vr.FAQID] = append(variantsByFAQ[vr.FAQID], faqengine.VariantDoc{
			VariantID:    vr.VariantID,
			Question:     vr.Question,
			QuestionNorm: vr.QuestionNorm,
			VariantType:  vr.VariantType,
			Weight:       vr.Weight,
		})
	}

	docs := make([]faqengine.DocItem, 0, len(itemRows))
	for _, ir := range itemRows {
		docs = append(docs, faqengine.DocItem{
			FAQID:         ir.FAQID,
			Product:       ir.Product,
			Module:        ir.Module,
			Question:      ir.Question,
			QuestionNorm:  ir.QuestionNorm,
			AnswerShort:   ir.AnswerShort,
			AnswerDetail:  ir.AnswerDetail,
			Keywords:      ir.Keywords,
			SourceURL:     ir.SourceURL,
			SourceArticle: ir.SourceArticle,
			Priority:      ir.Priority,
			Variants:      variantsByFAQ[ir.FAQID],
		})
	}

	return state.Version, docs, nil
}

func bumpIndexVersionTx(tx *gorm.DB) error {
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "index_name"}},
		DoUpdates: clause.Assignments(map[string]any{"version": gorm.Expr("version + 1")}),
	}).Create(&model.FAQIndexState{IndexName: defaultIndexName, Version: 2, Status: "READY"}).Error
}

// 业务变更和版本号同事务提交。提交后重建失败由巡检重试，不让客户端重放已提交的变更。
func (s *Service) changeIndex(ctx context.Context, apply func(*gorm.DB) error) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := apply(tx); err != nil {
			return err
		}
		return bumpIndexVersionTx(tx)
	})
	if err == nil {
		if refreshErr := s.refresh(ctx, afterCommit); refreshErr != nil {
			logger.L().Warn("FAQ 变更已提交，索引等待下次巡检刷新")
		}
	}
	return err
}

func (s *Service) AdminRebuildIndex(ctx context.Context) (*IndexRebuildResponse, error) {
	if err := bumpIndexVersionTx(s.db.WithContext(ctx)); err != nil {
		return nil, err
	}
	if err := s.RefreshIndexIfChanged(ctx, true); err != nil {
		return nil, err
	}
	snap := s.engine.Current()
	if snap == nil {
		return nil, context.Canceled
	}
	return &IndexRebuildResponse{Version: snap.Version(), DocCount: snap.Size()}, nil
}
