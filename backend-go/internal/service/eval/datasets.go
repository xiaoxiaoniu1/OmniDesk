package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ListDatasets 查询全部评测数据集。
func (s *Service) ListDatasets(ctx context.Context) ([]DatasetResponse, error) {
	var rows []model.RagEvalDataset
	if err := s.db.WithContext(ctx).Order("updated_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DatasetResponse, 0, len(rows))
	for i := range rows {
		out = append(out, toDatasetResponse(&rows[i]))
	}
	return out, nil
}

// CreateDataset 新建评测数据集。
func (s *Service) CreateDataset(ctx context.Context, name, description, operator string) (*DatasetResponse, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" || utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("数据集名称不能为空且不超过 128 字")
	}
	trimmedDesc := strings.TrimSpace(description)
	if utf8.RuneCountInString(trimmedDesc) > 512 {
		return nil, errcode.IllegalParam("数据集说明不能超过 512 字")
	}

	var count int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalDataset{}).Where("name = ?", trimmedName).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, errcode.IllegalParam("同名评测数据集已存在")
	}

	now := time.Now()
	row := model.RagEvalDataset{
		DatasetID:   ids.NewID(),
		Name:        trimmedName,
		Description: trimmedDesc,
		CaseCount:   0,
		CreatedBy:   strings.TrimSpace(operator),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return nil, errcode.IllegalParam("同名评测数据集已存在")
	}
	dto := toDatasetResponse(&row)
	return &dto, nil
}

// DeleteDataset 与用例写入按相同顺序锁定数据集，防止删除后又写入孤立用例。
func (s *Service) DeleteDataset(ctx context.Context, datasetID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockDataset(tx, datasetID)
		if err != nil {
			return err
		}
		if err := tx.Where("dataset_id = ?", ds.DatasetID).Delete(&model.RagEvalCase{}).Error; err != nil {
			return err
		}
		return tx.Delete(ds).Error
	})
}

// BootstrapDefaultDataset 从仓库内置 docs/rag-retrieval-cases.jsonl 幂等初始化默认回归基准集。
func (s *Service) BootstrapDefaultDataset(ctx context.Context, operator string) (*DatasetResponse, error) {
	casesPath := resolveDefaultFilePath(s.cfg.DefaultCasesPath, "docs/rag-retrieval-cases.jsonl")
	if casesPath == "" {
		return nil, errcode.IllegalParam("未找到默认测试集文件 docs/rag-retrieval-cases.jsonl")
	}
	casesBytes, err := os.ReadFile(casesPath)
	if err != nil {
		return nil, errcode.Internal("读取默认测试集文件失败")
	}
	referencesText := ""
	refPath := resolveDefaultFilePath("", "docs/rag-eval-references.jsonl")
	if refPath == "" {
		refPath = resolveDefaultFilePath("", "tools/rag-eval/references.jsonl")
	}
	if refPath != "" {
		if refBytes, readErr := os.ReadFile(refPath); readErr == nil {
			referencesText = string(refBytes)
		}
	}

	var ds model.RagEvalDataset
	err = s.db.WithContext(ctx).Where("name = ?", DefaultDatasetName).First(&ds).Error
	var datasetID string
	if errors.Is(err, gorm.ErrRecordNotFound) {
		created, createErr := s.CreateDataset(
			ctx,
			DefaultDatasetName,
			"由 docs/rag-retrieval-cases.jsonl 初始化的飞书客服核心回归题库",
			operator,
		)
		if createErr != nil {
			return nil, createErr
		}
		datasetID = created.DatasetID
	} else if err != nil {
		return nil, err
	} else {
		datasetID = ds.DatasetID
	}

	if _, err := s.ImportJSONL(ctx, datasetID, string(casesBytes), referencesText); err != nil {
		return nil, err
	}
	refreshed, err := s.requireDataset(ctx, datasetID)
	if err != nil {
		return nil, err
	}
	dto := toDatasetResponse(refreshed)
	return &dto, nil
}

func (s *Service) requireDataset(ctx context.Context, datasetID string) (*model.RagEvalDataset, error) {
	return loadDataset(s.db.WithContext(ctx), datasetID)
}

func lockDataset(tx *gorm.DB, datasetID string) (*model.RagEvalDataset, error) {
	if tx.Dialector.Name() != "sqlite" {
		return loadDataset(tx.Clauses(clause.Locking{Strength: "UPDATE"}), datasetID)
	}
	// SQLite 忽略 FOR UPDATE。以写语句开始事务，避免并发导入同时把读锁升级为写锁。
	id := strings.TrimSpace(datasetID)
	if id == "" {
		return nil, errcode.IllegalParam("数据集编号不能为空")
	}
	var ds model.RagEvalDataset
	result := tx.Model(&ds).Clauses(clause.Returning{}).Where("dataset_id = ?", id).UpdateColumn("updated_at", time.Now())
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, errcode.IllegalParam("评测数据集不存在")
	}
	return &ds, nil
}

func loadDataset(db *gorm.DB, datasetID string) (*model.RagEvalDataset, error) {
	id := strings.TrimSpace(datasetID)
	if id == "" {
		return nil, errcode.IllegalParam("数据集编号不能为空")
	}
	var ds model.RagEvalDataset
	if err := db.Where("dataset_id = ?", id).First(&ds).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测数据集不存在")
		}
		return nil, err
	}
	return &ds, nil
}

func toDatasetResponse(ds *model.RagEvalDataset) DatasetResponse {
	return DatasetResponse{
		DatasetID:   ds.DatasetID,
		Name:        ds.Name,
		Description: ds.Description,
		CaseCount:   ds.CaseCount,
		CreatedBy:   ds.CreatedBy,
		CreatedAt:   ds.CreatedAt,
		UpdatedAt:   ds.UpdatedAt,
	}
}

func resolveDefaultFilePath(configured, relFromRepoRoot string) string {
	var candidates []string
	if strings.TrimSpace(configured) != "" {
		candidates = append(candidates, strings.TrimSpace(configured))
	}
	if relFromRepoRoot != "" {
		candidates = append(candidates,
			relFromRepoRoot,
			filepath.Join("..", relFromRepoRoot),
			filepath.Join("..", "..", relFromRepoRoot),
			filepath.Join("..", "..", "..", relFromRepoRoot),
			filepath.Join("..", "..", "..", "..", relFromRepoRoot),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}
