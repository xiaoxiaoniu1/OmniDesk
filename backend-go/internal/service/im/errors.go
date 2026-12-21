package im

import (
	"context"
	"errors"
	"fmt"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// 未命中与数据库故障分开处理，避免将存储错误误报为权限或参数错误。
func missingAs(err, missing error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return missing
	}
	return err
}

// 后台任务和提交后的旁路通知不能回滚主事务。只记录操作和错误类型，
// 驱动及端口错误的原文可能含有 SQL 参数、私有链接或消息正文。
func reportFailure(operation string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	logger.L().Warn("IM operation failed", zap.String("operation", operation), zap.String("errorType", fmt.Sprintf("%T", err)))
}
