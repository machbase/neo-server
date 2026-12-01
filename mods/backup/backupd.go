package backup

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/spi"
)

var connectDefault = func(ctx context.Context) (*sql.Conn, error) {
	return spi.Connect(ctx, "sys")
}

func NewBackupd(opts ...Option) *Backupd {
	ret := &Backupd{
		log: logging.GetLog("backupd"),
	}
	for _, opt := range opts {
		opt(ret)
	}
	return ret
}

type Option func(s *Backupd)

type Backupd struct {
	log     logging.Log
	baseDir string
	cutset  string
	backup  backupState
	stateMu sync.RWMutex // guards backup; mutex below only serializes backup runs
	mutex   sync.Mutex
}

// backupSnapshot returns a copy of the current backup state, safe to read
// concurrently with the async worker in backupManager.
func (s *Backupd) backupSnapshot() backupState {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.backup
}

// mutateBackup applies fn to the backup state under the state lock, safe to
// call concurrently with backupSnapshot and other mutateBackup callers.
func (s *Backupd) mutateBackup(fn func(*backupState)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	fn(&s.backup)
}

func WithBackupdBaseDir(baseDir string) Option {
	return func(s *Backupd) {
		s.baseDir = baseDir
	}
}

func (s *Backupd) Start() error {
	s.log.Infof("backupd started at %s", s.baseDir)
	if runtime.GOOS == "windows" {
		s.cutset = "\\"
	} else {
		s.cutset = "/"
	}

	return nil
}

func (s *Backupd) Stop() {
	s.log.Infof("backupd stop")
}

func (s *Backupd) HttpRouter(r gin.IRouter) {
	r.GET("/archives", s.handleArchives)
	r.POST("/archive", s.handleArchive)
	r.GET("/archive/status", s.handleArchiveStatus)

	r.GET("/mounts", s.handleMounts)
	r.POST("/mounts/:name", s.handleMount)
	r.DELETE("/mounts/:name", s.handleUnmount)
}

func (s *Backupd) HttpHandler(ctx *gin.Context) {
	s.log.Info("backup api request", ctx.Request.Method, ctx.Request.RequestURI)
	ctx.JSON(http.StatusOK, gin.H{
		"message": "pong",
	})
}

func (s *Backupd) handleArchiveStatus(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	status := s.backupSnapshot()
	if !status.IsRunning {
		if status.err != nil {
			rsp["reason"] = status.Message
			rsp["elapse"] = time.Since(tick).String()
			ctx.JSON(http.StatusInternalServerError, rsp)
			return
		}
	}

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["data"] = status.Info
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}

type backupState struct {
	IsRunning bool
	Message   string
	err       error
	Info      BackupArchive
}

type BackupArchive struct {
	Type      string `json:"type" binding:"required"`
	Database  string `json:"database"`
	TableName string `json:"tableName"`
	Duration  struct {
		Type  string `json:"type" binding:"required"`
		After string `json:"after"`
		From  string `json:"from"`
		To    string `json:"to"`
	} `json:"duration"`
	Path string `json:"path" binding:"required"`
}

func (s *Backupd) handleArchive(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	originArchive := BackupArchive{}
	if err := ctx.ShouldBind(&originArchive); err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	copyArchive := originArchive

	if s.backupSnapshot().IsRunning {
		rsp["reason"] = "backup is running."
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	if !filepath.IsAbs(copyArchive.Path) {
		copyArchive.Path = filepath.Join(s.baseDir, copyArchive.Path)
	}

	if runtime.GOOS == "windows" {
		copyArchive.Path = strings.ReplaceAll(copyArchive.Path, "/", "\\")
	}

	backupDir := filepath.Dir(copyArchive.Path)
	if _, err := os.Stat(backupDir); os.IsNotExist(err) {
		if err = os.MkdirAll(backupDir, 0o755); err != nil {
			rsp["reason"] = err.Error()
			rsp["elapse"] = time.Since(tick).String()
			ctx.JSON(http.StatusBadRequest, rsp)
			return
		}
	}

	var backupTarget string
	switch strings.ToLower(copyArchive.Type) {
	case "database":
		backupTarget = "DATABASE"
		if copyArchive.Database != "" {
			backupTarget = fmt.Sprintf("DATABASE %s", client.QuoteIdentifier(copyArchive.Database))
		}
	case "table":
		if copyArchive.TableName == "" {
			rsp["reason"] = "table name is empty"
			rsp["elapse"] = time.Since(tick).String()
			ctx.JSON(http.StatusBadRequest, rsp)
			return
		}
		backupTarget = fmt.Sprintf("TABLE %s", copyArchive.TableName)
	default:
		rsp["reason"] = fmt.Sprintf("invalid backup %q", copyArchive.Type)
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	if runtime.GOOS == "windows" {
		copyArchive.Path = strings.ReplaceAll(copyArchive.Path, "\\", "\\\\")
	}

	var sqlText string
	switch strings.ToLower(copyArchive.Duration.Type) {
	case "full":
		sqlText = fmt.Sprintf("BACKUP %s INTO DISK = '%s'", backupTarget, copyArchive.Path)
	case "incremental":
		if !filepath.IsAbs(copyArchive.Duration.After) {
			copyArchive.Duration.After = filepath.Join(s.baseDir, copyArchive.Duration.After)
		}
		if runtime.GOOS == "windows" {
			copyArchive.Duration.After = strings.ReplaceAll(copyArchive.Duration.After, "/", "\\")
			copyArchive.Duration.After = strings.ReplaceAll(copyArchive.Duration.After, "\\", "\\\\")
		}
		sqlText = fmt.Sprintf("BACKUP %s AFTER '%s' INTO DISK = '%s'", backupTarget, copyArchive.Duration.After, copyArchive.Path)
	case "time":
		fromSQL := "0"
		if copyArchive.Duration.From != "" {
			fromSQL = copyArchive.Duration.From
		}
		toSQL := "sysdate"
		if copyArchive.Duration.To != "" {
			toSQL = fmt.Sprintf("FROM_UNIXTIME(%s)", copyArchive.Duration.To)
		}
		sqlText = fmt.Sprintf(`
		BACKUP %s FROM FROM_UNIXTIME(%s)
				  TO %s
				  INTO DISK = '%s'`,
			backupTarget, fromSQL, toSQL, copyArchive.Path,
		)
		sqlText = strings.TrimSpace(sqlText)
	default:
		rsp["reason"] = fmt.Sprintf("invalid backup type %q", copyArchive.Duration.Type)
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	conn, err := connectDefault(ctx.Request.Context())
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	s.backupManager(conn, originArchive, sqlText)

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}

func (s *Backupd) backupManager(conn *sql.Conn, archive BackupArchive, sqlText string) {
	go func() {
		defer conn.Close()

		if isLock := s.mutex.TryLock(); isLock {
			defer s.mutex.Unlock()
			s.mutateBackup(func(b *backupState) {
				b.IsRunning = true
				b.Info = archive
			})

			ctx := context.Background()
			// BACKUP TABLE only accepts a bare table name and always resolves it against the
			// connection's current database, so switch database first for a non-default target.
			if strings.ToLower(archive.Type) == "table" && archive.Database != "" {
				if _, err := conn.ExecContext(ctx, "USE "+client.QuoteIdentifier(archive.Database)); err != nil {
					s.mutateBackup(func(b *backupState) {
						b.err = err
						b.Message = err.Error()
						b.IsRunning = false
					})
					return
				}
			}

			if _, err := conn.ExecContext(ctx, sqlText); err != nil {
				s.mutateBackup(func(b *backupState) {
					b.err = err
					b.Message = err.Error()
					b.IsRunning = false
				})
			} else {
				s.mutateBackup(func(b *backupState) {
					b.err = nil
					b.Info = BackupArchive{}
					b.Message = ""
					b.IsRunning = false
				})
			}
		} else {
			s.mutateBackup(func(b *backupState) {
				b.IsRunning = true
			})
		}
	}()
}

type ArchiveInfo struct {
	Path      string `json:"path"`
	IsMount   bool   `json:"isMount"`
	MountName string `json:"mountName,omitempty"`
}

func (s *Backupd) handleArchives(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	dirs, err := os.ReadDir(s.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			rsp["success"] = true
			rsp["reason"] = "success"
			rsp["data"] = []ArchiveInfo{}
			rsp["elapse"] = time.Since(tick).String()
			ctx.JSON(http.StatusOK, rsp)
			return
		}
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	requestCtx := ctx.Request.Context()
	conn, err := connectDefault(requestCtx)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	defer conn.Close()

	rows, err := conn.QueryContext(requestCtx, "SELECT PATH, MOUNTDB FROM V$STORAGE_MOUNT_DATABASES")
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}
	defer rows.Close()

	mountMap := map[string]string{}
	for rows.Next() {
		var path, name string
		err = rows.Scan(&path, &name)
		if err != nil {
			break
		}
		if runtime.GOOS == "windows" {
			path = strings.ReplaceAll(path, "/", "\\")
		}
		mountMap[path] = name
	}
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	archiveInfos := []ArchiveInfo{}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		if dir.Name() == "SYSTEM_TABLESPACE" || dir.Name() == "TAG_TABLESPACE" {
			continue
		}
		name := filepath.Join(s.baseDir, dir.Name())
		subDir, err := os.ReadDir(name)
		if err != nil {
			rsp["reason"] = err.Error()
			rsp["elapse"] = time.Since(tick).String()
			ctx.JSON(http.StatusInternalServerError, rsp)
			return
		}
		for _, file := range subDir {
			if file.IsDir() {
				continue
			}
			if file.Name() == "backup.dat" {
				archiveInfo := ArchiveInfo{Path: dir.Name()}
				key := filepath.Join(s.baseDir, dir.Name())
				if val, ok := mountMap[key]; ok {
					archiveInfo.IsMount = true
					archiveInfo.MountName = val
				}
				archiveInfos = append(archiveInfos, archiveInfo)
				break
			}
		}
	}

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["data"] = archiveInfos
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}

func (s *Backupd) handleMount(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	name := ctx.Param("name")
	if name == "" {
		rsp["reason"] = "invalid mount name"
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	mount := struct {
		Path string `json:"path" binding:"required"`
	}{}

	if err := ctx.ShouldBind(&mount); err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	var sqlText string
	if filepath.IsAbs(mount.Path) {
		sqlText = fmt.Sprintf("MOUNT DATABASE '%s' TO '%s'", mount.Path, name)
	} else {
		baseMountPath := filepath.Join(s.baseDir, mount.Path)
		sqlText = fmt.Sprintf("MOUNT DATABASE '%s' TO '%s'", baseMountPath, name)
	}

	if runtime.GOOS == "windows" {
		sqlText = strings.ReplaceAll(sqlText, "\\", "\\\\")
	}

	requestCtx := ctx.Request.Context()
	conn, err := connectDefault(requestCtx)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	defer conn.Close()

	_, err = conn.ExecContext(requestCtx, sqlText)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}

func (s *Backupd) handleUnmount(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	name := ctx.Param("name")
	if name == "" {
		rsp["reason"] = "invalid mount name"
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	requestCtx := ctx.Request.Context()
	conn, err := connectDefault(requestCtx)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	defer conn.Close()

	sqlText := fmt.Sprintf("UNMOUNT DATABASE '%s'", name)
	_, err = conn.ExecContext(requestCtx, sqlText)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}

type StorageMount struct {
	Name            string `json:"name"`
	Path            string `json:"path"`
	BackupTBSID     int64  `json:"tbsid"`
	BackupSCN       int64  `json:"scn"`
	MountDB         string `json:"mountdb"`
	DBBeginTime     string `json:"dbBeginTime"`
	DBEndTime       string `json:"dbEndTime"`
	BackupBeginTime string `json:"backupBeginTime"`
	BackupEndTime   string `json:"backupEndTime"`
	Flag            int    `json:"flag"`
}

func (s *Backupd) handleMounts(ctx *gin.Context) {
	tick := time.Now()
	rsp := gin.H{"success": false, "reason": "not specified"}

	requestCtx := ctx.Request.Context()
	conn, err := connectDefault(requestCtx)
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	defer conn.Close()

	rows, err := conn.QueryContext(requestCtx, "SELECT * FROM V$STORAGE_MOUNT_DATABASES")
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}
	defer rows.Close()

	mounts := []StorageMount{}
	for rows.Next() {
		mount := StorageMount{}
		err = rows.Scan(&mount.Name, &mount.Path, &mount.BackupTBSID, &mount.BackupSCN, &mount.MountDB, &mount.DBBeginTime, &mount.DBEndTime, &mount.BackupBeginTime, &mount.BackupEndTime, &mount.Flag)
		if err != nil {
			break
		}

		if strings.HasPrefix(mount.Path, s.baseDir) {
			mount.Path = strings.TrimPrefix(mount.Path, s.baseDir+s.cutset)
		}

		mounts = append(mounts, mount)
	}
	if err != nil {
		rsp["reason"] = err.Error()
		rsp["elapse"] = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	rsp["success"] = true
	rsp["reason"] = "success"
	rsp["data"] = mounts
	rsp["elapse"] = time.Since(tick).String()
	ctx.JSON(http.StatusOK, rsp)
}
