package database

import (
	"context"

	"github.com/sjzar/chatlog/internal/wechatdb/folded"
)

func (s *Service) GetFolded(ctx context.Context) (*folded.Result, error) {
	if s.conf.GetPlatform() != "darwin" || s.conf.GetVersion() != 3 {
		return nil, folded.ErrUnsupported
	}
	return folded.Query(ctx, s.conf.GetWorkDir())
}
