package downloading

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"github.com/panjf2000/ants/v2"
	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/database"
	"github.com/unkmonster/tmd/internal/downloader"
	"github.com/unkmonster/tmd/internal/entity"
	"github.com/unkmonster/tmd/internal/twitter"
	"github.com/unkmonster/tmd/internal/utils"
)

func isRetryableUserFetchError(err error) bool {
	return twitter.IsRetryableAPIError(err)
}

func calcUserDepth(exist int, total int) int {
	if exist >= total {
		return 1
	}

	miss := total - exist
	depth := miss / twitter.AvgTweetsPerPage
	if miss%twitter.AvgTweetsPerPage != 0 {
		depth++
	}
	if exist == 0 {
		depth++
	}
	return depth
}

func BatchUserDownload(ctx context.Context, client *resty.Client, db *sqlx.DB, users []userInListEntity, dir string, autoFollow bool, additional []*resty.Client, dwn downloader.Downloader, fileWriter downloader.FileWriter, opts RuntimeOptions, progress BatchProgressFunc) ([]*TweetInEntity, BatchDownloadSummary, error) {
	if len(users) == 0 {
		return nil, BatchDownloadSummary{}, nil
	}
	maxDownloadRoutine := opts.normalizedMaxDownloadRoutine()
	log.Debugf("[batch] Preprocess start users=%d workers=%d auto_follow=%t", len(users), maxDownloadRoutine, autoFollow)

	uidToUser := make(map[uint64]*twitter.User)
	for _, u := range users {
		if u.user == nil {
			continue
		}
		uidToUser[u.user.Id] = u.user
	}

	tweetChan := make(chan PackagedTweet, maxDownloadRoutine)
	errChan := make(chan PackagedTweet, maxDownloadRoutine)
	prodwg := sync.WaitGroup{}
	conswg := sync.WaitGroup{}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	syncState := newBatchSyncState()

	symlinkWarnCount := 0

	panicHandler := func() {
		if r := recover(); r != nil {
			cancel(fmt.Errorf("%v", r))
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, false)
			log.Errorf("[batch] Worker panic recovered error=%q", fmt.Sprint(r))
			log.Debugf("[batch] Worker panic stack=%q", string(buf[:n]))
		}
	}

	missingTweets := 0
	depthByEntity := make(map[*entity.UserEntity]int)
	userEntityHeap := utils.NewHeap(func(lhs, rhs *entity.UserEntity) bool {
		luser, ruser := uidToUser[lhs.UserId()], uidToUser[rhs.UserId()]
		lOnlyMater := luser != nil && luser.IsProtected && luser.Followstate == twitter.FS_FOLLOWING
		rOnlyMaster := ruser != nil && ruser.IsProtected && ruser.Followstate == twitter.FS_FOLLOWING

		if lOnlyMater == rOnlyMaster {
			return depthByEntity[lhs] > depthByEntity[rhs]
		}
		return lOnlyMater
	})

	start := time.Now()

	// 统计未关注且受保护的账户（无法下载内容的用户）
	var protectedUnfollowedUsers []*twitter.User
	for _, u := range users {
		if u.user != nil && u.user.IsProtected && u.user.Followstate == twitter.FS_UNFOLLOW {
			protectedUnfollowedUsers = append(protectedUnfollowedUsers, u.user)
		}
	}
	if len(protectedUnfollowedUsers) > 0 {
		names := make([]string, 0, len(protectedUnfollowedUsers))
		for _, u := range protectedUnfollowedUsers {
			names = append(names, "@"+u.ScreenName)
		}
		log.Warnf("[batch] Protected users skipped count=%d users=%q", len(protectedUnfollowedUsers), strings.Join(names, ", "))
	}

	func() {
		defer panicHandler()
		userNames := make([]string, 0, len(users))
		for _, u := range users {
			if u.user != nil {
				userNames = append(userNames, u.user.ScreenName)
			}
		}
		if len(userNames) > 0 {
			summary := strings.Join(userNames, ", ")
			if len(userNames) > 5 {
				summary = strings.Join(userNames[:5], ", ") + fmt.Sprintf("... (+%d more)", len(userNames)-5)
			}
			log.Infof("[batch] Downloading %d user(s): %s", len(userNames), summary)
		}
		log.Debug("[batch] Preprocessing users")

		for _, userInLST := range users {
			var pathEntity *entity.UserEntity
			var err error
			user := userInLST.user
			leid := userInLST.leid

			if shouldIgnoreUser(user) {
				continue
			}

			pathEntity, loaded := syncState.loadUser(user.Id)
			if !loaded {
				pathEntity, err = syncUserAndEntity(db, user, dir, opts.normalizedMaxFileNameLen())
				if err != nil {
					log.Warnf("[batch] User sync failed user=%q error=%q", user.Title(), err.Error())
					continue
				}
				syncState.storeUser(user.Id, pathEntity)

				upath, _ := pathEntity.Path()
				linkds, err := database.GetUserLinks(db, user.Id)
				if err != nil {
					log.Warnf("[batch] User links load failed user=%q error=%q", user.Title(), err.Error())
				}
				for _, linkd := range linkds {
					if err = updateUserLink(linkd, db, upath); err != nil {
						symlinkWarnCount++
						if symlinkWarnCount == 1 {
							log.Warnf("[batch] Symlink update failed user=%q error=%q", user.Title(), err.Error())
						}
					}
					syncState.markListUser(int(linkd.ParentLstEntityId), user.Id)
				}

				if user.MediaCount != 0 && user.IsVisiable() {
					exist := 0
					if pathEntity.MediaCountValid() {
						exist = int(pathEntity.MediaCount())
					}
					missingTweets += max(0, user.MediaCount-exist)
					depthByEntity[pathEntity] = calcUserDepth(exist, user.MediaCount)
					userEntityHeap.Push(pathEntity)
				}

				if user.IsProtected && user.Followstate == twitter.FS_UNFOLLOW && autoFollow {
					if err := twitter.FollowUser(ctx, client, user); err != nil {
						log.Warnf("[batch] Auto-follow failed user=%q error=%q", user.Title(), err.Error())
					} else {
						log.Debugf("[batch] Auto-follow requested user=%q", user.Title())
					}
				}
			}

			if leid == 0 {
				continue
			}
			if !syncState.markListUser(leid, user.Id) {
				continue
			}

			upath, _ := pathEntity.Path()
			linkname, err := pathEntity.Name()
			if err != nil {
				log.Warnf("[batch] Entity name failed user=%q error=%q", user.Title(), err.Error())
				continue
			}

			curlink := &database.UserLink{}
			curlink.Name = linkname
			curlink.ParentLstEntityId = int32(leid)
			curlink.UserId = user.Id

			if err := linkUserInList(db, curlink, upath); err != nil {
				symlinkWarnCount++
				if symlinkWarnCount == 1 {
					log.Warnf("[batch] Symlink create failed user=%q error=%q", user.Title(), err.Error())
				}
			}
		}
	}()

	if userEntityHeap.Empty() {
		log.Infof("[batch] No visible entities to download users=%d dur=%s", len(users), time.Since(start))
		return nil, BatchDownloadSummary{}, nil
	}
	log.Debugf("[batch] Preprocess complete entities=%d missing_tweets=%d dur=%s", userEntityHeap.Size(), missingTweets, time.Since(start))
	log.Debugf("[batch] Real members count=%d", userEntityHeap.Size())
	log.Debugf("[batch] Missing tweets count=%d", missingTweets)
	if symlinkWarnCount > 0 {
		log.Warnf("[batch] Symlink failures=%d hint=check_symlink_privilege_or_locked_target", symlinkWarnCount)
	}

	totalUsers := userEntityHeap.Size()
	summary := BatchDownloadSummary{TotalEntities: totalUsers}
	var completedUsers atomic.Int64
	var failedTweets atomic.Int64
	type userProgressState struct {
		total     int
		completed int
		current   string
	}
	userProgress := make(map[int]*userProgressState)
	var progressMu sync.Mutex

	reportProgress := func(current string) {
		if progress == nil {
			return
		}
		progress(BatchProgress{
			Total:     totalUsers,
			Completed: int(completedUsers.Load()),
			Failed:    int(failedTweets.Load()),
			Current:   current,
		})
	}

	markUserDone := func(current string) {
		completedUsers.Add(1)
		reportProgress(current)
	}

	producer := func(ent *entity.UserEntity) {
		defer prodwg.Done()
		defer panicHandler()

		user := uidToUser[ent.UserId()]
		if user == nil {
			log.Warnf("[batch] User missing uid=%d", ent.UserId())
			markUserDone("")
			return
		}

		entityName, nameErr := ent.Name()
		if nameErr != nil {
			log.Warnf("[batch] Entity name failed user=%q error=%q", user.Title(), nameErr.Error())
			markUserDone(user.ScreenName)
			return
		}

		minTime, err := ent.LatestReleaseTime()
		if err != nil {
			log.Warnf("[batch] Latest release time failed entity=%q error=%q", entityName, err.Error())
			markUserDone(user.ScreenName)
			return
		}
		log.Debugf("[batch] User media fetch start user=%q", user.Title())
		tweets, err := user.GetMediasWithPool(ctx, client, additional, &utils.TimeRange{Min: minTime})
		if ctx.Err() != nil {
			userEntityHeap.Push(ent)
			return
		}
		if errors.Is(err, twitter.ErrNoAvailableClient) {
			log.Debugf("[batch] No client available user=%q", user.Title())
			userEntityHeap.Push(ent)
			cancel(fmt.Errorf("no client available"))
			return
		}
		if err != nil {
			if len(tweets) == 0 {
				log.Warnf("[batch] User media fetch failed entity=%q error=%q", entityName, err.Error())
				markUserDone(user.ScreenName)
				return
			}
			// 分页未完成：保留已拉取的推文并不推进 latest_release_time，
			// 避免跳过尚未拉到的更早页面。
			log.Warnf("[batch] User media fetch partial entity=%q fetched=%d error=%q", entityName, len(tweets), err.Error())
		}

		eid, idErr := ent.Id()
		if idErr != nil {
			log.Warnf("[batch] Entity id failed entity=%q error=%q", entityName, idErr.Error())
			markUserDone(user.ScreenName)
			return
		}

		if len(tweets) == 0 {
			if err := database.UpdateUserEntityMediaCount(db, eid, user.MediaCount); err != nil {
				log.Errorf("[batch] Media count update failed entity=%q error=%q", entityName, err.Error())
			}
			markUserDone(user.ScreenName)
			return
		}
		progressMu.Lock()
		userProgress[eid] = &userProgressState{total: len(tweets), current: user.ScreenName}
		progressMu.Unlock()
		reportProgress(user.ScreenName)

		for _, tw := range tweets {
			pt := TweetInEntity{Tweet: tw, Entity: ent}
			select {
			case tweetChan <- &pt:
			case <-ctx.Done():
				return
			}
		}

		if err == nil {
			if err := database.UpdateUserEntityTweetStat(db, eid, tweets[0].CreatedAt, user.MediaCount); err != nil {
				log.Errorf("[batch] Tweet stat update failed entity=%q error=%q", entityName, err.Error())
			}
		}
	}

	config := workerConfig{
		ctx:            ctx,
		wg:             &conswg,
		cancel:         cancel,
		downloader:     dwn,
		fileWriter:     fileWriter,
		pathResolver:   utils.NewUniquePathResolver(),
		maxFileNameLen: opts.normalizedMaxFileNameLen(),
	}
	if progress != nil {
		config.onTweetDone = func(pt PackagedTweet, failed bool) {
			current := ""
			tweet := pt.GetTweet()
			if tweet != nil && tweet.Creator != nil {
				current = tweet.Creator.ScreenName
			}

			failedCount := int(failedTweets.Load())
			if failed {
				failedCount = int(failedTweets.Add(1))
			}

			userDone := false
			if tie, ok := pt.(*TweetInEntity); ok && tie.Entity != nil {
				if current == "" {
					if user := uidToUser[tie.Entity.UserId()]; user != nil {
						current = user.ScreenName
					}
				}
				if eid, err := tie.Entity.Id(); err == nil {
					progressMu.Lock()
					if state, ok := userProgress[eid]; ok {
						state.completed++
						if current == "" {
							current = state.current
						}
						if state.completed >= state.total {
							delete(userProgress, eid)
							userDone = true
						}
					}
					progressMu.Unlock()
				}
			}
			if userDone {
				completedUsers.Add(1)
			}
			progress(BatchProgress{
				Total:     totalUsers,
				Completed: int(completedUsers.Load()),
				Failed:    failedCount,
				Current:   current,
			})
		}
	}
	for i := 0; i < maxDownloadRoutine; i++ {
		conswg.Add(1)
		go tweetDownloader(&config, errChan, tweetChan)
	}

	// Producer 并发由 max_user_fetch_concurrent 控制，避免一开始就打出过多请求触发 Cloudflare 1015。
	producerPool, err := ants.NewPool(min(opts.normalizedMaxUserFetchConcurrent(), userEntityHeap.Size()))
	if err != nil {
		return nil, summary, err
	}
	defer producerPool.Release()

	go func() {
		for !userEntityHeap.Empty() && ctx.Err() == nil {
			selected := []int{}
			for count := 0; count < userTweetRateLimit && ctx.Err() == nil; {
				entity, depth, ok := popNextBatchEntity(userEntityHeap, depthByEntity, count, userTweetRateLimit, markUserDone)
				if !ok {
					break
				}
				if entity == nil {
					continue
				}

				prodwg.Add(1)
				if err := producerPool.Submit(func() {
					producer(entity)
				}); err != nil {
					prodwg.Done()
					log.Errorf("[batch] Producer submit failed error=%q", err.Error())
					cancel(err)
					break
				}
				selected = append(selected, depth)

				count += depth
			}
			log.Debugf("[batch] Selected depths count=%d values=%q", len(selected), fmt.Sprint(selected))
			prodwg.Wait()
		}
		close(tweetChan)
		log.Debugf("[batch] Tweet fetch complete dur=%s", time.Since(start))

		conswg.Wait()
		close(errChan)
	}()

	fails := []*TweetInEntity{}
	for pt := range errChan {
		fails = append(fails, pt.(*TweetInEntity))
	}
	log.Debugf("[batch] Unable to start users=%d", userEntityHeap.Size())
	log.Debugf("[batch] Complete entities=%d failed_tweets=%d unable_to_start=%d dur=%s", totalUsers, len(fails), userEntityHeap.Size(), time.Since(start))
	return fails, summary, context.Cause(ctx)
}

func popNextBatchEntity(
	userEntityHeap *utils.Heap[*entity.UserEntity],
	depthByEntity map[*entity.UserEntity]int,
	currentDepth int,
	limit int,
	markUserDone func(string),
) (*entity.UserEntity, int, bool) {
	next, ok := userEntityHeap.TryPeek()
	if !ok {
		return nil, 0, false
	}

	depth := depthByEntity[next]
	if depth > limit {
		entityName, nameErr := next.Name()
		if nameErr != nil {
			entityName = fmt.Sprintf("(uid:%d)", next.UserId())
		}
		log.Warnf("[batch] User depth exceeds limit entity=%q depth=%d", entityName, depth)
		_, _ = userEntityHeap.TryPop()
		markUserDone(entityName)
		return nil, 0, true
	}

	if currentDepth+depth > limit {
		return nil, 0, false
	}

	next, ok = userEntityHeap.TryPop()
	return next, depth, ok
}

func linkUserInList(db *sqlx.DB, curlink *database.UserLink, upath string) error {
	linkpath, err := curlink.Path(db)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(linkpath), 0755); err != nil {
		return err
	}
	// ensureUserSymlink 在目标已存在时会校验并替换陈旧链接，避免链接与库记录不一致。
	if err := ensureUserSymlink(upath, linkpath); err != nil {
		return err
	}
	return database.CreateUserLink(db, curlink)
}
