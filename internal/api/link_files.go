package api

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/database"
	"github.com/unkmonster/tmd/internal/logging"
)

// 用户链接在磁盘上表现为列表目录里的符号链接（或目录链接）。
// 数据库行与链接文件必须成对维护：只删行会留下无法追踪的孤儿链接，
// 只改名不改文件会让下次下载按新名字重建出第二份链接。

// stagedLinkRemoval 把链接文件改名到同目录临时名，后续可回滚或提交删除。
// 这样文件被占用等失败不会在删除用户/链接的中途留下不可恢复的删除。
type stagedLinkRemoval struct {
	originalPath string
	stagedPath   string
}

func stageUserLinkRemoval(path string) (*stagedLinkRemoval, error) {
	if path == "" {
		return nil, nil
	}
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect user link %q: %w", path, err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".tmd-link-remove-*")
	if err != nil {
		return nil, fmt.Errorf("reserve temporary user link path: %w", err)
	}
	tempPath := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return nil, fmt.Errorf("close temporary user link path %q: %w", tempPath, err)
	}
	if err := os.Remove(tempPath); err != nil {
		return nil, fmt.Errorf("release temporary user link path %q: %w", tempPath, err)
	}
	if err := os.Rename(path, tempPath); err != nil {
		return nil, fmt.Errorf("stage user link %q for removal: %w", path, err)
	}
	return &stagedLinkRemoval{originalPath: path, stagedPath: tempPath}, nil
}

func (s *stagedLinkRemoval) rollback() error {
	if s == nil || s.stagedPath == "" {
		return nil
	}
	if _, err := os.Lstat(s.originalPath); err == nil {
		return fmt.Errorf("restore user link: destination %q already exists", s.originalPath)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect user link restore path %q: %w", s.originalPath, err)
	}
	if err := os.Rename(s.stagedPath, s.originalPath); err != nil {
		return fmt.Errorf("restore user link %q: %w", s.originalPath, err)
	}
	return nil
}

func (s *stagedLinkRemoval) commit() error {
	if s == nil || s.stagedPath == "" {
		return nil
	}
	if err := os.Remove(s.stagedPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove staged user link %q: %w", s.stagedPath, err)
	}
	return nil
}

func rollbackStagedLinkRemovals(staged []*stagedLinkRemoval) {
	for i := len(staged) - 1; i >= 0; i-- {
		if err := staged[i].rollback(); err != nil {
			log.Errorf("[api] User link rollback failed path=%q error=%q", logging.Path(staged[i].originalPath), err.Error())
		}
	}
}

func commitStagedLinkRemovals(staged []*stagedLinkRemoval) {
	for _, item := range staged {
		if err := item.commit(); err != nil {
			log.Warnf("[api] Staged user link cleanup failed path=%q error=%q", logging.Path(item.stagedPath), err.Error())
		}
	}
}

// stageUserLinkRemovals 暂存删除某个用户的全部链接文件；任一失败则整体回滚。
func (s *Server) stageUserLinkRemovals(userID uint64) ([]*stagedLinkRemoval, error) {
	links, err := database.GetUserLinks(s.db, userID)
	if err != nil {
		return nil, err
	}
	staged := make([]*stagedLinkRemoval, 0, len(links))
	for _, link := range links {
		path := userLinkPath(s.db, link)
		if path == "" {
			continue
		}
		item, err := stageUserLinkRemoval(path)
		if err != nil {
			log.Errorf("[api] User link stage remove failed user_id=%d path=%q error=%q", userID, logging.Path(path), err.Error())
			rollbackStagedLinkRemovals(staged)
			return nil, err
		}
		if item != nil {
			staged = append(staged, item)
		}
	}
	return staged, nil
}

// renameUserLinkFile 跟随改名把链接文件移到新名字；源不存在时不算错误。
// 返回是否真的移动过，便于数据库失败时回滚。
func renameUserLinkFile(oldPath, newPath string) (bool, error) {
	if oldPath == "" || newPath == "" || oldPath == newPath {
		return false, nil
	}
	if _, err := os.Lstat(oldPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect user link %q: %w", oldPath, err)
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		return false, fmt.Errorf("rename user link %q -> %q: %w", oldPath, newPath, err)
	}
	return true, nil
}

// sameFilePath 判断两个路径是否指向同一位置（Windows 下忽略大小写）。
func sameFilePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil {
		a, b = absA, absB
	} else {
		a, b = filepath.Clean(a), filepath.Clean(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// userLinkPath 计算链接文件路径；父列表实体已不存在时返回空串（对应目录已消失）。
func userLinkPath(db interface {
	Get(dest interface{}, query string, args ...interface{}) error
}, link *database.UserLink) string {
	if link == nil {
		return ""
	}
	path, err := link.PathWithTx(db)
	if err != nil || path == "" {
		log.Debugf("[api] User link path unavailable link_id=%d error=%q", link.Id, safeErrText(err))
		return ""
	}
	return path
}

func safeErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
