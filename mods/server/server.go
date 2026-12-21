package server

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-server/v8/jsh/engine"
	"github.com/machbase/neo-server/v8/jsh/service"
	"github.com/machbase/neo-server/v8/jsh/viz"
	"github.com/machbase/neo-server/v8/mods"
	"github.com/machbase/neo-server/v8/mods/backup"
	"github.com/machbase/neo-server/v8/mods/bridge"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/mods/model"
	"github.com/machbase/neo-server/v8/mods/pgwire"
	"github.com/machbase/neo-server/v8/mods/tql"
	"github.com/machbase/neo-server/v8/mods/trigger/subscriber"
	"github.com/machbase/neo-server/v8/mods/trigger/timer"
	"github.com/machbase/neo-server/v8/mods/util"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/machbase/neo-server/v8/spi/machsvr"
	"golang.org/x/crypto/ssh"
)

type Server struct {
	Config

	log       logging.Log
	navel     *net.TCPConn
	navelLock sync.RWMutex
	mqttd     *mqttd
	httpd     *httpd
	sshd      *sshd
	bakd      *backup.Backupd
	// pgwired is read by the statz collector, which starts before it.
	pgwired atomic.Pointer[pgwire.Server]

	hasHead    bool // if Server contains head (http, mqtt, ssh) servers
	hasEngine  bool // if Server contains machbase engine
	machEngine *machsvr.Database

	bridgeSvc     *bridge.Service
	timerSvc      *timer.Service
	subscriberSvc *subscriber.Service

	authorizedKeysDir string
	licenseFilePath   string
	licenseFileTime   time.Time
	databaseCreated   bool

	proxyMgr          *ProxyManager
	serviceController *service.Controller
	fileService       *WorkspaceFileSystem
	models            *model.Provider
	apiTokenVerifier  *ApiTokenVerifier
	x509CertVerifier  *X509CertVerifier

	startupTime      time.Time
	servicePorts     map[string][]*spi.ServicePort
	servicePortsLock sync.RWMutex

	certDirPath           string
	prefDirPath           string
	homeDirPath           string
	authorizedSshKeysLock sync.RWMutex

	neoShellAddress string
}

// ///////////////////////////
// test purpose only, not set in normal execution
var binExecutable string
var serverAfterStartC chan struct{}
var serverBeforeStopC chan struct{}
var lastStartedServer *Server

type modelUserContextKey struct{}

func contextWithModelUser(ctx context.Context, user string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelUserContextKey{}, user)
}

func modelUserScopeFromContext(ctx context.Context) (model.UserScope, error) {
	if ctx == nil {
		return model.UserScope{}, errors.New("context is nil")
	}
	user, _ := ctx.Value(modelUserContextKey{}).(string)
	if strings.TrimSpace(user) == "" {
		return model.UserScope{}, errors.New("model user is not specified")
	}
	return model.UserScope{User: user}, nil
}

func NewServer(conf *Config) (*Server, error) {
	if err := conf.Http.validateTimeouts(); err != nil {
		return nil, err
	}
	if err := conf.PgWire.validate(); err != nil {
		return nil, err
	}
	if navelCord := os.Getenv(NAVEL_ENV); navelCord != "" {
		if port, err := strconv.ParseInt(navelCord, 10, 64); err == nil {
			conf.NavelCord = &NavelCordConfig{
				Port: int(port),
			}
		}
	}
	// --file "/=/dir,/a=/other" mounts "/dir" at "/work" and "/other" at "/work/a"
	specs, err := ParseFileDirs(conf.FileDirs)
	if err != nil {
		return nil, fmt.Errorf("invalid --file, %w", err)
	}
	if conf.fileFlagSet && !slices.ContainsFunc(specs, func(spec MountSpec) bool {
		return spec.MountPoint == "/"
	}) {
		executable, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve default --file root: %w", err)
		}
		execDir, err := filepath.Abs(filepath.Dir(executable))
		if err != nil {
			return nil, fmt.Errorf("resolve default --file root: %w", err)
		}
		specs = append([]MountSpec{{MountPoint: "/", Dir: execDir}}, specs...)
		conf.implicitFileRoot = execDir
	}
	conf.FileDirs = make([]string, len(specs))
	for i, spec := range specs {
		conf.FileDirs[i] = spec.String()
	}
	return &Server{
		Config:       *conf,
		servicePorts: make(map[string][]*spi.ServicePort),
		proxyMgr:     NewProxyManager(),
	}, nil
}

func (s *Server) Executable() (string, error) {
	if binExecutable != "" {
		return binExecutable, nil
	}
	return os.Executable()
}

func Restore(dataDir string, backupDir string) error {
	stat, err := os.Stat(dataDir)
	if os.IsNotExist(err) {
		return fmt.Errorf("machbase home directory '%s' does not exist", dataDir)
	}
	if stat.IsDir() == false {
		return fmt.Errorf("machbase home '%s' is not a directory", dataDir)
	}
	stat, err = os.Stat(filepath.Join(dataDir, "dbs"))
	if os.IsNotExist(err) {
		fmt.Printf("dbs directory does not exist, creating '%s'...\n", filepath.Join(dataDir, "dbs"))
		if err := os.MkdirAll(filepath.Join(dataDir, "dbs"), 0755); err != nil {
			return fmt.Errorf("failed to create dbs directory: %v", err)
		}
		fmt.Printf("dbs directory created.\n")
	} else if stat.IsDir() == false {
		return fmt.Errorf("dbs path exists but is not a directory, '%s'", filepath.Join(dataDir, "dbs"))
	}

	if lst, err := os.ReadDir(filepath.Join(dataDir, "dbs")); err != nil {
		return fmt.Errorf("failed to read dbs directory: %v", err)
	} else if len(lst) != 0 {
		return fmt.Errorf("dbs directory is not empty, '%s'", filepath.Join(dataDir, "dbs"))
	}

	if err := machsvr.Initialize(dataDir, 0, machsvr.OPT_SIGHANDLER_OFF); err != nil {
		return err
	}
	if err := machsvr.RestoreDatabase(backupDir); err != nil {
		return err
	} else {
		fmt.Printf("restore completed from '%s' to '%s'\n", backupDir, dataDir)
	}
	return nil
}

func (s *Server) Start() error {
	if serverAfterStartC != nil {
		lastStartedServer = s
		defer close(serverAfterStartC)
	}
	if serverBeforeStopC != nil {
		util.AddShutdownHook(func() { close(serverBeforeStopC) })
	}

	s.startupTime = time.Now()
	s.log = logging.GetLog("neosvr")

	s.hasHead = !s.headlessMode
	s.hasEngine = !strings.HasPrefix(s.DataDir, "machbase://")
	if !s.hasHead && !s.hasEngine {
		return fmt.Errorf("headless mode is not possible alongside head-only mode, %s", s.DataDir)
	}

	if err := s.preparePrefDir(); err != nil {
		return err
	}
	if s.Jwt.Secret == "" {
		secret, err := loadOrCreateJwtSecret(s.prefDirPath)
		if err != nil {
			return fmt.Errorf("jwt secret: %w", err)
		}
		s.Jwt.Secret = secret
	}

	if err := s.prepareHomeDir(); err != nil {
		return err
	}

	if err := s.startModelService(); err != nil {
		return err
	}

	if err := s.preparePorts(); err != nil {
		return err
	}

	if err := JwtConfigure(&s.Jwt); err != nil {
		return err
	}

	if s.hasEngine {
		if err := s.startMachbaseSvr(); err != nil {
			return err
		}
	} else {
		if err := s.startMachbaseCli(); err != nil {
			return err
		}
	}

	if !s.NoBanner {
		s.log.Infof("\n%s", mods.GenBanner())
	}

	spi.SetServerInfoProvider(s.getServerInfoMap)
	spi.SetServerPortsProvider(s.getServicePorts)

	if s.hasEngine {
		if err := s.checkAndInstallLicense(); err != nil {
			return err
		}
		// native port
		s.log.Infof("MACH Listen tcp://%s:%d", s.Machbase.BIND_IP_ADDRESS, s.Machbase.PORT_NO)
		// headless mode, print the ready message and return
		if !s.hasHead {
			dbInitInfo := ""
			if s.databaseCreated {
				dbInitInfo = fmt.Sprintf("\n\n >> New database created at '%s'", s.homeDirPath)
			}
			s.log.Infof("%s\n\n  ready in %s", dbInitInfo, time.Since(s.startupTime).Round(time.Millisecond).String())
			return nil
		}

		// init script
		if err := s.runInitScripts(); err != nil {
			return err
		}
		// backup service
		if err := s.startBackupService(); err != nil {
			return err
		}
	}

	//
	// From this point, the server has head, so initiate the head services (http, mqtt, ssh)
	//

	// tqlLoader
	tql.Init()

	// metrics
	startServerMetrics(s)

	// server side file system
	if err := s.startServerFileSystem(); err != nil {
		return err
	}

	// bridge and triggers
	if err := s.startBridgeAndTriggerService(); err != nil {
		return err
	}

	// mqtt server
	if err := s.startMqttServer(); err != nil {
		return fmt.Errorf("mqtt server: %w", err)
	}

	// service manager
	if err := s.initServiceController(); err != nil {
		return fmt.Errorf("service controller: %w", err)
	}

	// http server
	if err := s.startHttpServer(); err != nil {
		return fmt.Errorf("http server: %w", err)
	}

	// shells initialize
	if err := s.initShellProvider(); err != nil {
		return fmt.Errorf("shell provider: %w", err)
	}

	// ssh shell server
	if err := s.startSshServer(); err != nil {
		return fmt.Errorf("ssh server: %w", err)
	}

	// PostgreSQL wire protocol listener
	if err := s.startPgWireServer(); err != nil {
		return fmt.Errorf("pg wire server: %w", err)
	}

	sharedPorts := map[string][]string{}
	for svc, ports := range s.servicePorts {
		for _, p := range ports {
			sharedPorts[svc] = append(sharedPorts[svc], p.Address)
		}
	}
	// This code for the shared info is temporary.
	// We need to consider more about what information
	// should be shared and how to share it in the future.
	if err := s.writeSharedInfo("/share/ports.json", sharedPorts); err != nil {
		return fmt.Errorf("write shared ports info, %w", err)
	}
	// TODO: remove the default credential info from shared info
	// This can not work well. Becuase the password can be changed by users.
	machHost, machPort, err := s.getBestMachPort()
	if err != nil {
		return fmt.Errorf("best MACH port, %s", err.Error())
	}
	sharedInfo := map[string]any{
		"host":     machHost,
		"port":     machPort,
		"user":     "sys",
		"password": "manager",
	}
	if err := s.writeSharedInfo("/share/db.json", sharedInfo); err != nil {
		return fmt.Errorf("write shared db info, %w", err)
	}
	userEnv := "USER"
	if runtime.GOOS == "windows" {
		userEnv = "USERNAME"
	}
	fileDir := s.fileRootDir()
	sharedInfo = map[string]interface{}{
		"machbase": map[string]any{
			"home":   s.Config.DataDir,
			"file":   fileDir,
			"preset": s.MachbasePreset.String(),
		},
		"process": map[string]any{
			"pid":  os.Getpid(),
			"ppid": os.Getppid(),
			"uid":  os.Getuid(),
			"user": os.Getenv(userEnv),
		},
		"http": map[string]any{
			"listeners":         s.Config.Http.Listeners,
			"enable-token-auth": s.Config.Http.EnableTokenAuth,
		},
		"mqtt": map[string]any{
			"listeners":         s.Config.Mqtt.Listeners,
			"enable-token-auth": s.Config.Mqtt.EnableTokenAuth,
			"enable-tls":        s.Config.Mqtt.EnableTls,
		},
	}
	if err := s.writeSharedInfo("/share/boot.json", sharedInfo); err != nil {
		return fmt.Errorf("write shared boot options, %w", err)
	}

	s.addVStatFile("/share/now.json", func() []byte {
		return []byte(fmt.Sprintf(`{"now":%q}`+"\n", time.Now().Format(time.RFC3339Nano)))
	})

	// ready message
	svcPorts, err := s.getServicePorts("http")
	if err != nil {
		return fmt.Errorf("service ports, %s", err.Error())
	}
	readyMsg := []string{}
	for _, p := range svcPorts {
		readyMsg = append(readyMsg, representativePort(p.Address))
	}
	dbInitInfo := ""
	if s.databaseCreated {
		dbInitInfo = strings.Join([]string{
			fmt.Sprintf("\n\n >> New database created at '%s'", s.homeDirPath),
			"\n >> Open web browser, login username 'sys' password 'manager'.",
		}, "\n")
	}
	s.log.Infof("%s\n\n  machbase-neo web running at:\n\n%s\n\n  ready in %s",
		dbInitInfo, strings.Join(readyMsg, "\n"), time.Since(s.startupTime).Round(time.Millisecond).String())

	// navel cord
	if s.NavelCord != nil {
		s.StartNavelCord()
	}

	return nil
}

func (s *Server) Stop() {
	util.RunShutdownHooks()
	tql.Deinit()
	spi.CleanUp()
	if s.machEngine != nil {
		if err := machsvr.StopDatabase(); err != nil {
			s.log.Warnf("db shutdown; %s", err.Error())
		}
		s.machEngine = nil
	}
	s.log.Infof("shutdown.")
}

func (s *Server) requestShutdown() {
	if s.notifyShutdown != nil {
		s.notifyShutdown()
	}
}

func (s *Server) startMachbaseSvr() error {
	s.log.Infof("apply machbase '%s' preset", s.MachbasePreset)
	confFilePath := filepath.Join(s.homeDirPath, "conf", "machbase.conf")
	if _, err := os.Stat(confFilePath); err != nil {
		if err := applyMachbaseConfig(confFilePath, &s.Machbase); err != nil {
			return fmt.Errorf("machbase.conf, %s", err.Error())
		}
	} else if rewrite, err := s.checkRewriteMachbaseConf(confFilePath); err != nil {
		return err
	} else if rewrite {
		if err := s.rewriteMachbaseConf(confFilePath); err != nil {
			return fmt.Errorf("machbase.conf, %s", err.Error())
		}
	}

	s.log.Infof("apply machbase init option: %d", s.MachbaseInitOption)
	if err := machsvr.Initialize(s.homeDirPath, s.Machbase.PORT_NO, s.MachbaseInitOption); err != nil {
		return fmt.Errorf("initialize database failed, %s", err.Error())
	}
	if !machsvr.ExistsDatabase() {
		s.log.Info("create database")
		if err := machsvr.CreateDatabase(); err != nil {
			return fmt.Errorf("create database failed, %s", err.Error())
		}
		s.databaseCreated = true
	}

	// create database instance
	if sysdb, err := machsvr.StartDatabase(machsvr.DatabaseOption{}); err != nil {
		return fmt.Errorf("start database failed, %s", err.Error())
	} else {
		s.machEngine = sysdb
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.machEngine.ConnectTrust(ctx, "sys")
	if err != nil {
		return fmt.Errorf("database connect failed, %s", err.Error())
	}
	// check if the server keys are exist, if not, register the keys
	if err := s.registerServerKeys(ctx, conn); err != nil {
		return err
	}
	conn.Close()

	var defaultKey crypto.PrivateKey
	var defaultUser string = "sys"
	if key, err := api.LoadPrivateKeyFromFile(s.ServerPrivateKeyPath()); err != nil {
		return fmt.Errorf("load server private key failed, %s", err.Error())
	} else {
		defaultKey = key
	}
	pem, err := os.ReadFile(s.ServerPrivateKeyPath())
	if err != nil {
		return fmt.Errorf("read server private key failed, %s", err.Error())
	}

	spi.SetDefaultDSN(map[string]string{
		"host":            "127.0.0.1",
		"port":            fmt.Sprintf("%d", s.Machbase.PORT_NO),
		"statement_cache": "auto",
		"user":            defaultUser,
		"auth_key_pem":    string(pem),
	})
	spi.SetDefaultKey(defaultUser, defaultKey)
	pool, err := spi.DefaultPool()
	if err != nil {
		return fmt.Errorf("default pool at 127.0.0.1:%d: %w", s.Machbase.PORT_NO, err)
	}
	pool.SetMaxOpenConns(s.Config.MaxOpenConn)
	pool.SetMaxIdleConns(s.Config.MaxIdleConn)
	pool.SetConnMaxLifetime(s.Config.ConnMaxLifetime)
	pool.SetConnMaxIdleTime(s.Config.ConnMaxIdleTime)

	spi.StartAppendWorkers()
	util.AddShutdownHook(func() {
		spi.StopAppendWorkers()
	})

	// migrate old ssh keys if exists
	migrateCtx, cancelMigration := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelMigration()
	sqlConn, err := pool.Conn(migrateCtx)
	if err != nil {
		return fmt.Errorf("get sql connection, %s", err.Error())
	}
	defer sqlConn.Close()
	if err := s.migrateAuthorizedSshKeys(migrateCtx, sqlConn, "sys"); err != nil {
		return err
	}
	return nil
}

func (s *Server) startMachbaseCli() error {
	host, port, user, password, err := parseMachbaseAddress(s.DataDir)
	if err != nil {
		return err
	}
	if user == "" {
		user = "sys"
	}
	if password == "" {
		password = "manager"
	}

	db, err := sql.Open("machbase", fmt.Sprintf("host=%s;port=%d;user=%s;password=%s", host, port, user, password))
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// check if the server keys are exist, if not, register the keys
	if err := s.registerServerKeysSql(ctx, conn); err != nil {
		return err
	}
	// migrate old ssh keys if exists
	if err := s.migrateAuthorizedSshKeys(ctx, conn, "sys"); err != nil {
		return err
	}

	var defaultKey crypto.PrivateKey
	if key, err := api.LoadPrivateKeyFromFile(s.ServerPrivateKeyPath()); err != nil {
		return fmt.Errorf("load server private key failed, %s", err.Error())
	} else {
		defaultKey = key
	}

	pem, _ := os.ReadFile(s.ServerPrivateKeyPath())
	spi.SetDefaultDSN(map[string]string{
		"host":            host,
		"port":            fmt.Sprintf("%d", port),
		"statement_cache": "auto",
		"user":            user,
		"auth_key_pem":    string(pem),
	})
	spi.SetDefaultKey(user, defaultKey)
	pool, err := spi.DefaultPool()
	if err != nil {
		return fmt.Errorf("default pool at %s: %w", net.JoinHostPort(host, strconv.Itoa(port)), err)
	}
	pool.SetMaxOpenConns(s.Config.MaxOpenConn)
	pool.SetMaxIdleConns(s.Config.MaxIdleConn)
	pool.SetConnMaxLifetime(s.Config.ConnMaxLifetime)
	pool.SetConnMaxIdleTime(s.Config.ConnMaxIdleTime)

	spi.StartAppendWorkers()
	util.AddShutdownHook(func() {
		spi.StopAppendWorkers()
	})
	return nil
}

func (s *Server) AddServicePort(svc string, addr string) error {
	svc = strings.ToLower(svc)
	if strings.HasPrefix(addr, "tcp://") {
		u, err := url.Parse(addr)
		if err != nil {
			return fmt.Errorf("%s address invalid, %s", svc, err.Error())
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil {
			return fmt.Errorf("%s host:port invalid syntax, %s", svc, err.Error())
		}
		lsnrHost := net.ParseIP(host)
		if lsnrHost.Equal(net.IPv4zero) || lsnrHost.Equal(net.IPv6zero) {
			addrs := util.FindAllAddresses(lsnrHost)
			for _, addr := range addrs {
				lsnrPort := fmt.Sprintf("tcp://%s:%s", addr.IP.String(), port)
				s.servicePortsLock.Lock()
				lst := s.servicePorts[svc]
				lst = append(lst, &spi.ServicePort{Service: svc, Address: lsnrPort})
				s.servicePorts[svc] = lst
				s.servicePortsLock.Unlock()
			}
		} else {
			s.servicePortsLock.Lock()
			lst := s.servicePorts[svc]
			lst = append(lst, &spi.ServicePort{Service: svc, Address: addr})
			s.servicePorts[svc] = lst
			s.servicePortsLock.Unlock()
		}
	} else {
		s.servicePortsLock.Lock()
		lst := s.servicePorts[svc]
		lst = append(lst, &spi.ServicePort{Service: svc, Address: addr})
		s.servicePorts[svc] = lst
		s.servicePortsLock.Unlock()
	}
	return nil
}

func representativePort(addr string) string {
	addr = strings.Replace(addr, "tcp://", "http://", 1)
	if strings.HasPrefix(addr, "http://127.0.0.1:") {
		addr = fmt.Sprintf("  > Local:   %s", addr)
	} else if strings.HasPrefix(addr, "unix://") {
		addr = fmt.Sprintf("  > Unix:    %s", filepath.FromSlash(strings.TrimPrefix(addr, "unix://")))
	} else {
		addr = fmt.Sprintf("  > Network: %s", addr)
	}
	return addr
}

// returns host, port, user, password, error
func parseMachbaseAddress(addrStr string) (string, int, string, string, error) {
	addr, err := url.Parse(addrStr)
	if err != nil {
		return "", 0, "", "", fmt.Errorf("invalid --data address for headless mode, %s", addrStr)
	}
	if addr.Scheme != "machbase" {
		return "", 0, "", "", fmt.Errorf("invalid --data address for headless mode, %s", addrStr)
	}
	if addr.Host == "" {
		return "", 0, "", "", fmt.Errorf("invalid --data address for headless mode, %s", addrStr)
	}
	if addr.Port() == "" {
		return "", 0, "", "", fmt.Errorf("invalid --data address for headless mode, %s", addrStr)
	}
	host := strings.TrimSuffix(addr.Host, ":"+addr.Port())
	port := 0
	if p, err := strconv.ParseInt(addr.Port(), 10, 32); err == nil {
		port = int(p)
	} else {
		return "", 0, "", "", fmt.Errorf("invalid --data address for headless mode, %s", addrStr)
	}
	user := ""
	pass := ""
	if addr.User != nil {
		user = addr.User.Username()
		pass, _ = addr.User.Password()
	}
	return host, port, user, pass, nil
}

func (s *Server) preparePorts() error {
	// port-check MACH
	if s.hasEngine {
		if err := s.checkListenPort(fmt.Sprintf("tcp://%s:%d", s.Machbase.BIND_IP_ADDRESS, s.Machbase.PORT_NO)); err != nil {
			return fmt.Errorf("MACH port not available, %s", err.Error())
		} else {
			machPort := fmt.Sprintf("tcp://%s:%d", s.Machbase.BIND_IP_ADDRESS, s.Machbase.PORT_NO)
			if err := s.AddServicePort("mach", machPort); err != nil {
				return fmt.Errorf("MACH port not available, %s", err.Error())
			}
		}
	} else {
		host, port, _, _, err := parseMachbaseAddress(s.DataDir)
		if err != nil {
			return fmt.Errorf("invalid --data address for headless mode, %s", s.DataDir)
		}
		if err := s.AddServicePort("mach", fmt.Sprintf("tcp://%s:%d", host, port)); err != nil {
			return fmt.Errorf("MACH port not available, %s", err.Error())
		}
	}
	if s.hasHead {
		// port-check HTTP
		for _, addr := range s.Http.Listeners {
			if err := s.checkListenPort(addr); err != nil {
				return fmt.Errorf("HTTP port not available, %s", err.Error())
			}
			s.AddServicePort("http", addr)
		}
		// port-check MQTT
		for _, addr := range s.Mqtt.Listeners {
			if err := s.checkListenPort(addr); err != nil {
				return fmt.Errorf("MQTT port not available, %s", err.Error())
			}
			s.AddServicePort("mqtt", addr)
		}
		// port-check SSHD
		for _, addr := range s.Shell.Listeners {
			if err := s.checkListenPort(addr); err != nil {
				return fmt.Errorf("SSHD port not available, %s", err.Error())
			}
			s.AddServicePort("shell", addr)
		}
		// port-check PostgreSQL wire
		for _, addr := range s.PgWire.listeners() {
			if err := s.checkListenPort(addr); err != nil {
				return fmt.Errorf("PgWire port not available, %s", err.Error())
			}
			s.AddServicePort("pgwire", addr)
		}
	}
	return nil
}

func (s *Server) preparePrefDir() error {
	if path, err := filepath.Abs(s.PrefDir); err != nil {
		return fmt.Errorf("prefDir: %s", err.Error())
	} else {
		s.prefDirPath = path
	}
	if err := util.MkDirIfNotExists(filepath.Dir(s.prefDirPath)); err != nil {
		return fmt.Errorf("prefDir: %s", err.Error())
	}
	if err := mkDirIfNotExists(s.prefDirPath); err != nil {
		return fmt.Errorf("prefDir: %s", err.Error())
	}
	s.certDirPath = filepath.Join(s.prefDirPath, "cert")
	if err := mkDirIfNotExistsMode(s.certDirPath, 0700); err != nil {
		return fmt.Errorf("prefDir cert: %s", err.Error())
	}
	if err := s.mkKeysIfNotExists(); err != nil {
		return fmt.Errorf("prefDir keys: %s", err.Error())
	}

	s.authorizedKeysDir = filepath.Join(s.certDirPath, "authorized_keys")
	if err := mkDirIfNotExistsMode(s.authorizedKeysDir, 0700); err != nil {
		return fmt.Errorf("prefDir authorized keys: %s", err.Error())
	}

	s.licenseFilePath = filepath.Join(s.prefDirPath, "license.dat")
	if stat, err := os.Stat(s.licenseFilePath); err == nil && !stat.IsDir() {
		s.licenseFileTime = stat.ModTime()
	}
	return nil
}

func (s *Server) prepareHomeDir() error {
	if !s.hasEngine {
		bin, err := os.Executable()
		if err != nil {
			return err
		}
		if path, err := filepath.Abs(filepath.Dir(bin)); err != nil {
			return err
		} else {
			s.homeDirPath = filepath.Join(path, "machbase_home")
		}
	} else {
		if path, err := filepath.Abs(s.DataDir); err != nil {
			return fmt.Errorf("datadir, %s", err.Error())
		} else {
			s.homeDirPath = path
		}
	}

	if err := mkDirIfNotExists(s.homeDirPath); err != nil {
		return fmt.Errorf("machbase_home, %s", err.Error())
	}

	if s.hasEngine {
		if err := mkDirIfNotExists(filepath.Join(s.homeDirPath, "conf")); err != nil {
			return fmt.Errorf("machbase conf, %s", err.Error())
		}
		if err := mkDirIfNotExists(filepath.Join(s.homeDirPath, "dbs")); err != nil {
			return fmt.Errorf("machbase dbs, %s", err.Error())
		}
		if err := mkDirIfNotExists(filepath.Join(s.homeDirPath, "trc")); err != nil {
			return fmt.Errorf("machbase trc, %s", err.Error())
		}
	}
	return nil
}

func (s *Server) startModelService() error {
	if !s.hasHead {
		return nil
	}
	s.models = model.NewProvider(
		model.WithExperimentModeProvider(func() bool { return s.ExperimentMode }),
	)
	s.apiTokenVerifier = NewApiTokenVerifier(s.models)
	s.x509CertVerifier = NewX509CertVerifier(s.models)
	return nil
}

func (s *Server) startBackupService() error {
	if s.BackupDir != "" {
		if backupDirAbs, err := filepath.Abs(s.BackupDir); err != nil {
			s.log.Errorf("Can not decide absolute path for backup dir, %s", err.Error())
		} else {
			s.bakd = backup.NewBackupd(backup.WithBackupdBaseDir(backupDirAbs))
		}
	}
	if s.bakd != nil {
		if err := s.bakd.Start(); err != nil {
			return err
		}
		util.AddShutdownHook(func() { s.bakd.Stop() })
	}
	return nil
}

func (s *Server) startServerFileSystem() error {
	if s.implicitFileRoot != "" {
		s.log.Infof("File root %s => %q (implicit executable directory: --file has no '/' mount)", WorkMountPoint, s.implicitFileRoot)
	}
	fail := func(err error) error {
		if errors.Is(err, engine.ErrMountConflict) && s.implicitFileRoot != "" {
			err = fmt.Errorf("%w; root mount %q -> %q was added implicitly from the executable directory because --file has no '/' mount; specify an explicit root with --file '/=/path/to/workspace,...'", err, WorkMountPoint, s.implicitFileRoot)
		}
		err = fmt.Errorf("server side file system: %w", err)
		s.log.Error(err.Error())
		return err
	}
	serverFs, err := NewWorkspaceFileSystem(s.FileDirs)
	if err != nil {
		return fail(err)
	}
	for _, spec := range serverFs.MountSpecs() {
		s.log.Infof("File mount %s => %s", spec.WorkMountPoint(), spec.Dir)
	}
	for _, warn := range serverFs.CheckWorkMounts() {
		s.log.Warn(warn)
	}
	if err := serverFs.ValidateWorkMounts(); err != nil {
		return fail(err)
	}
	s.fileService = serverFs
	return nil
}

// fileRootDir returns the host directory of the --file root mount ("/work"),
// or an empty string if no root is mounted.
func (s *Server) fileRootDir() string {
	for _, d := range s.Config.FileDirs {
		if strings.HasPrefix(d, "/=") {
			return strings.TrimPrefix(d, "/=")
		}
	}
	return ""
}

func (s *Server) checkAndInstallLicense() error {
	if !s.licenseFileTime.IsZero() {
		stat, err := os.Stat(filepath.Join(s.homeDirPath, "conf", "license.dat"))
		if err != nil || stat.ModTime().Sub(s.licenseFileTime) < 0 {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn, err := spi.Connect(ctx, "sys")
			if err != nil {
				s.log.Error("ERR", err.Error())
				return err
			}
			if _, err = spi.InstallLicenseFile(ctx, conn, s.licenseFilePath); err != nil {
				s.log.Warn("set license fail,", err.Error())
			} else {
				s.log.Info("set license success")
			}
			if err := conn.Close(); err != nil {
				s.log.Warn("ERR", err.Error())
			}
		}
	}
	return nil
}

func (s *Server) runInitScripts() error {
	if len(s.CreateDBQueries) > 0 && s.databaseCreated {
		if err := s.runSqlScripts("CreateDBQueries", s.CreateDBQueries); err != nil {
			s.log.Error("ERR", err.Error())
			return err
		}
	}

	if len(s.CreateDBScriptFiles) > 0 && s.databaseCreated {
		for _, f := range s.CreateDBScriptFiles {
			if f == "" {
				continue
			}
			if err := s.runSqlScriptFile("CreateDBScriptFiles", f); err != nil {
				return err
			}
		}
	}

	if len(s.StartupQueries) > 0 {
		if err := s.runSqlScripts("StartupQueries", s.StartupQueries); err != nil {
			s.log.Error("ERR", err.Error())
			return err
		}
	}

	if len(s.StartupScriptFiles) > 0 {
		for _, f := range s.StartupScriptFiles {
			if f == "" {
				continue
			}
			if err := s.runSqlScriptFile("StartupScriptFiles", f); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) startBridgeAndTriggerService() error {
	tqlLoader := tql.NewLoader(s.fileService)
	s.timerSvc = timer.NewService(
		timer.WithVerbose(false),
		timer.WithProvider(s.models),
		timer.WithTqlLoader(tqlLoader),
	)
	s.subscriberSvc = subscriber.NewService(
		subscriber.WithProvider(s.models),
		subscriber.WithTqlLoader(tqlLoader),
	)

	s.bridgeSvc = bridge.NewService()
	bridge.SetBridgeProvider(s.models)

	if err := s.bridgeSvc.Start(); err != nil {
		return err
	}
	util.AddShutdownHook(func() { s.bridgeSvc.Stop() })

	if err := s.timerSvc.Start(); err != nil {
		return err
	}
	util.AddShutdownHook(func() { s.timerSvc.Stop() })
	if err := s.subscriberSvc.Start(); err != nil {
		return err
	}
	util.AddShutdownHook(func() { s.subscriberSvc.Stop() })
	return nil
}

func (s *Server) startMqttServer() error {
	if len(s.Mqtt.Listeners) == 0 {
		return nil
	}
	var tlsConf *tls.Config
	if s.Mqtt.EnableTls {
		serverCert := s.Mqtt.ServerCertPath
		if len(serverCert) == 0 {
			serverCert = s.ServerCertificatePath()
		}
		serverKey := s.Mqtt.ServerKeyPath
		if len(serverKey) == 0 {
			serverKey = s.ServerPrivateKeyPath()
		}
		if cfg, err := LoadTlsConfig(serverCert, serverKey, false, true); err != nil {
			return fmt.Errorf("mqtt server, %s", err.Error())
		} else {
			tlsConf = cfg
		}
	}
	opts := []MqttOption{
		WithMqttAuthServer(s, s.Mqtt.EnableTokenAuth && !s.Mqtt.EnableTls),
		WithMqttMaxMessageSizeLimit(s.Mqtt.MaxMessageSizeLimit),
		WithMqttTqlLoader(tql.NewLoader(s.fileService)),
		WithMqttWsHandleListener(s.Http.Listeners),
	}
	if s.Mqtt.EnableTls {
		if s.x509CertVerifier == nil {
			return errors.New("x509 certificate verifier is not available")
		}
		opts = append(opts, WithMqttX509CertVerifier(s.x509CertVerifier))
	}
	if s.Mqtt.EnablePersistence {
		mqtt_dir := filepath.Join(s.homeDirPath, "mqtt", "data")
		opts = append(opts, WithMqttBadgerPersistent(mqtt_dir))
	}

	// mqtt server listeners
	for _, addr := range s.Mqtt.Listeners {
		if strings.HasPrefix(addr, "ws://") || strings.HasPrefix(addr, "wss://") {
			addr = strings.TrimPrefix(addr, "ws://")
			addr = strings.TrimPrefix(addr, "wss://")
			opts = append(opts, WithMqttWebsocketListener(addr, tlsConf))
		} else if strings.HasPrefix(addr, "unix://") {
			addr = strings.TrimPrefix(addr, "unix://")
			opts = append(opts, WithMqttUnixSockListener(addr))
		} else {
			addr = strings.TrimPrefix(addr, "tcp://")
			addr = strings.TrimPrefix(addr, "tls://")
			opts = append(opts, WithMqttTcpListener(addr, tlsConf))
		}
	}
	if mqttd, err := NewMqtt(opts...); err != nil {
		return fmt.Errorf("mqtt server, %s", err.Error())
	} else {
		s.mqttd = mqttd
	}
	if err := s.mqttd.Start(); err != nil {
		return fmt.Errorf("mqtt server, %s", err.Error())
	}
	util.AddShutdownHook(func() { s.mqttd.Stop() })
	return nil
}

func (s *Server) startHttpServer() error {
	if len(s.Http.Listeners) == 0 {
		return nil
	}
	opts := []HttpOption{
		WithHttpLicenseFilePath(s.licenseFilePath),
		WithHttpEulaFilePath(filepath.Join(s.prefDirPath, "EULA.TXT")),
		WithHttpListenAddress(s.Http.Listeners...),
		WithHttpAuthServer(s, s.Http.EnableTokenAuth),
		WithHttpTqlLoader(tql.NewLoader(s.fileService)),
		WithHttpServerSideFileSystem(s.fileService),
		WithHttpDebugMode(s.Http.DebugMode, s.Http.DebugLatency),
		WithHttpExperimentModeProvider(func() bool { return s.ExperimentMode }),
		WithHttpPathMap("data", s.homeDirPath),
		WithHttpLinger(s.Http.Linger),
		WithHttpWriteBufSize(s.Http.WriteBufSize),
		WithHttpReadBufSize(s.Http.ReadBufSize),
		WithHttpKeepAlive(s.Http.KeepAlive),
		WithHttpReadHeaderTimeout(s.Http.ReadHeaderTimeout),
		WithHttpIdleTimeout(s.Http.IdleTimeout),
		WithHttpStatzAllow(s.Http.AllowStatz...),
		WithHttpStatzToken(s.Http.StatzToken),
		WithHttpQueryCypher(s.Http.QueryCypher),
	}
	if s.mqttd != nil {
		if h := s.mqttd.WsHandlerFunc(); h != nil {
			opts = append(opts, WithHttpMqttWsHandlerFunc(h))
		}
	}
	shellPorts, _ := s.getServicePorts("shell")
	shellAddrs := []string{}
	for _, sp := range shellPorts {
		shellAddrs = append(shellAddrs, sp.Address)
	}
	opts = append(opts, WithHttpNeoShellAddress(shellAddrs...))
	if s.Http.WebDir != "" {
		stat, err := os.Stat(s.Http.WebDir)
		if err != nil {
			return err
		}
		if !stat.IsDir() {
			return fmt.Errorf("web ui path is not a directory")
		}
		opts = append(opts, WithHttpWebDir(s.Http.WebDir))
	}
	if httpd, err := NewHttp(opts...); err != nil {
		return fmt.Errorf("http server, %s", err.Error())
	} else {
		s.httpd = httpd
	}
	if err := s.httpd.Start(); err != nil {
		return fmt.Errorf("http server, %s", err.Error())
	}
	util.AddShutdownHook(func() { s.httpd.Stop() })

	spi.SetDefaultHttpEndpoint(s.Http.Listeners)
	tql.SetHttpAddresses(s.Http.Listeners)
	tql.SetServerKeyPath(s.ServerPrivateKeyPath())
	tql.StartCache(tql.CacheOption{MaxCapacity: 500})
	util.AddShutdownHook(func() { tql.StopCache() })

	return nil
}

func (s *Server) startSshServer() error {
	if len(s.Shell.Listeners) == 0 {
		return nil
	}
	if sshd, err := NewSsh(
		WithSshListenAddress(s.Shell.Listeners...),
		WithSshServerKeyPath(s.ServerPrivateKeyPath()),
		WithSshIdleTimeout(s.Shell.IdleTimeout),
		WithSshAuthServer(s),
		WithSshMotdMessage(fmt.Sprintf("machbase-neo %s %s", mods.VersionString(), mods.Edition())),
	); err != nil {
		return err
	} else {
		s.sshd = sshd
	}
	if err := s.sshd.Start(); err != nil {
		return err
	}
	util.AddShutdownHook(func() { s.sshd.Stop() })
	return nil
}

// serviceLauncher returns the command that starts service processes.
// Services see only the root mount at "/work"; when rootless, the empty source
// mounts a virtual "/work" so the child does not fall back to its current directory.
func serviceLauncher(executable string, workspacePath string) []string {
	return []string{executable, "jsh", "-v", "/work=" + workspacePath}
}

func (s *Server) initServiceController() error {
	executable, _ := os.Executable()
	workspacePath := s.fileRootDir()
	var workFS fs.FS
	launcher := serviceLauncher(executable, workspacePath)
	if workspacePath == "" {
		virtualFS := engine.NewVirtualFS()
		if err := virtualFS.Mkdir("/etc"); err != nil {
			return fmt.Errorf("mkdir virtual service config directory: %w", err)
		}
		if err := virtualFS.Mkdir("/etc/services"); err != nil {
			return fmt.Errorf("mkdir virtual service config directory: %w", err)
		}
		workFS = virtualFS
	} else {
		confPath := filepath.Join(workspacePath, "etc", "services")
		if _, err := os.Stat(confPath); os.IsNotExist(err) {
			err = os.MkdirAll(confPath, 0755)
			if err != nil {
				return fmt.Errorf("mkdir %s, %s", confPath, err.Error())
			}
		}
		workFS = os.DirFS(workspacePath)
	}
	// the service controller keeps the root-only visibility: only "/work" is mounted
	ctrl, err := service.NewController(&service.ControllerConfig{
		Launcher: launcher,
		// how to manage service configs by controller
		ConfigDir: "/work/etc/services",
		Mounts: engine.FSTabs{
			{MountPoint: "/work", FS: workFS},
		},
	})
	if err != nil {
		return err
	}
	ctrl.OnServiceLifecycle(func(event service.ServiceLifecycleEvent) {
		if event.Action == service.ServiceLifecycleStopped {
			s.cleanupServiceProxies(event.Name)
		}
	})
	s.serviceController = ctrl
	s.registerJsonRpcHandlers()
	if err := ctrl.Start(func(sc *service.Config, action string, err error) {
		s.log.Infof("service %s %s, error: %v", sc.Name, action, err)
	}); err != nil {
		s.serviceController = nil
		return err
	}
	s.AddServicePort("servicectl", ctrl.Address())

	util.AddShutdownHook(func() {
		s.serviceController.Stop(func(sc *service.Config, action string, err error) {
			s.log.Infof("service %s %s, error: %v", sc.Name, action, err)
		})
	})

	tql.SetServiceControllerAddress(ctrl.Address())
	tql.SetServiceWorkspace(workspacePath)

	return nil
}

func (s *Server) addVStatFile(name string, fn func() []byte) {
	prop := engine.VirtualFileProperty{
		CreateTime: time.Now(),
		ModTime:    time.Now(),
		Mode:       0400,
	}
	s.serviceController.AddSharedFile(name, fn, prop)
}

func (s *Server) registerJsonRpcHandlers() {
	ctl := s.serviceController
	if ctl == nil {
		return
	}
	ctl.RegisterJsonRpcHandler("markdown.render", s.rpcMarkdownRender)
	ctl.RegisterJsonRpcHandler("vizspec.render", viz.RPCVizspecRender)
	ctl.RegisterJsonRpcHandler("vizspec.export", viz.RPCVizspecExport)
	ctl.RegisterJsonRpcHandler("server.info.get", s.getServerInfo)
	ctl.RegisterJsonRpcHandler("server.info.statz", statzViz)
	ctl.RegisterJsonRpcHandler("server.info.query", statzQuery)
	ctl.RegisterJsonRpcHandler("server.info.keys", statzKeys)
	ctl.RegisterJsonRpcHandler("service.port.list", s.getServicePorts)
	ctl.RegisterJsonRpcHandler("proxy.register", s.registerProxy)
	ctl.RegisterJsonRpcHandler("proxy.unregister", s.unregisterProxy)
	ctl.RegisterJsonRpcHandler("proxy.list", s.listProxies)
	ctl.RegisterJsonRpcHandler("proxy.get", s.getProxy)
	ctl.RegisterJsonRpcHandler("shell.list", s.listShells)
	ctl.RegisterJsonRpcHandler("shell.add", s.addShell)
	ctl.RegisterJsonRpcHandler("shell.copy", s.copyShell)
	ctl.RegisterJsonRpcHandler("shell.update", s.updateShell)
	ctl.RegisterJsonRpcHandler("shell.delete", s.deleteShell)
	ctl.RegisterJsonRpcHandler("bridge.list", s.listBridges)
	ctl.RegisterJsonRpcHandler("bridge.get", s.getBridge)
	ctl.RegisterJsonRpcHandler("bridge.add", s.addBridge)
	ctl.RegisterJsonRpcHandler("bridge.delete", s.deleteBridge)
	ctl.RegisterJsonRpcHandler("bridge.test", s.testBridge)
	ctl.RegisterJsonRpcHandler("bridge.stats", s.statsBridge)
	ctl.RegisterJsonRpcHandler("bridge.exec", s.execBridge)
	ctl.RegisterJsonRpcHandler("bridge.query", s.queryBridge)
	ctl.RegisterJsonRpcHandler("bridge.result.fetch", s.fetchResultBridge)
	ctl.RegisterJsonRpcHandler("bridge.result.close", s.closeResultBridge)
	ctl.RegisterJsonRpcHandler("sshkey.list", s.listSshKeys)
	ctl.RegisterJsonRpcHandler("sshkey.add", s.addSshKey)
	ctl.RegisterJsonRpcHandler("sshkey.delete", s.deleteSshKey)
	ctl.RegisterJsonRpcHandler("key.list", s.listKeys)
	ctl.RegisterJsonRpcHandler("key.generate", s.genKey)
	ctl.RegisterJsonRpcHandler("key.delete", s.deleteKey)
	ctl.RegisterJsonRpcHandler("token.list", s.listApiTokens)
	ctl.RegisterJsonRpcHandler("token.generate", s.generateApiToken)
	ctl.RegisterJsonRpcHandler("token.delete", s.deleteApiToken)
	ctl.RegisterJsonRpcHandler("server.certificate.get", s.getServerCertificate)
	ctl.RegisterJsonRpcHandler("timer.list", s.listTimers)
	ctl.RegisterJsonRpcHandler("timer.get", s.getTimer)
	ctl.RegisterJsonRpcHandler("timer.add", s.addTimer)
	ctl.RegisterJsonRpcHandler("timer.update", s.updateTimer)
	ctl.RegisterJsonRpcHandler("timer.delete", s.deleteTimer)
	ctl.RegisterJsonRpcHandler("timer.start", s.startTimer)
	ctl.RegisterJsonRpcHandler("timer.stop", s.stopTimer)
	ctl.RegisterJsonRpcHandler("subscriber.list", s.listSubscribers)
	ctl.RegisterJsonRpcHandler("subscriber.get", s.getSubscriber)
	ctl.RegisterJsonRpcHandler("subscriber.add", s.addSubscriber)
	ctl.RegisterJsonRpcHandler("subscriber.update", s.updateSubscriber)
	ctl.RegisterJsonRpcHandler("subscriber.delete", s.deleteSubscriber)
	ctl.RegisterJsonRpcHandler("subscriber.start", s.startSubscriber)
	ctl.RegisterJsonRpcHandler("subscriber.stop", s.stopSubscriber)
	// TODO: add schedule.status
	ctl.RegisterJsonRpcHandler("server.shutdown", s.Shutdown)
	ctl.RegisterJsonRpcHandler("http.debug.set", s.setHttpDebug)
	ctl.RegisterJsonRpcHandler("session.list", s.listSessions)
	ctl.RegisterJsonRpcHandler("session.kill", s.killSession)
	ctl.RegisterJsonRpcHandler("session.stat", s.statSession)
	ctl.RegisterJsonRpcHandler("session.limit.get", s.getSessionLimit)
	ctl.RegisterJsonRpcHandler("session.limit.set", s.setSessionLimit)
	ctl.RegisterJsonRpcHandler("sql.split", s.splitSqlStatements)
	ctl.RegisterJsonRpcHandler("http.split", s.splitHttpStatements)
	ctl.RegisterJsonRpcHandler("lsp.diagnostics", rpcLspDiagnostics)
	ctl.RegisterJsonRpcHandler("lsp.completion", rpcLspCompletion)
	ctl.RegisterJsonRpcHandler("lsp.hover", rpcLspHover)
	ctl.RegisterJsonRpcHandler("lsp.signature", rpcLspSignatureHelp)
	ctl.RegisterJsonRpcHandler("lsp.metadata", rpcLspMetadata)
}

// find most feasible MACH port from s.servicePorts and return it.
func (s *Server) getBestMachPort() (string, int, error) {
	ports, err := s.getServicePorts("mach")
	if err != nil {
		return "", 0, err
	}
	if len(ports) == 0 {
		return "", 0, fmt.Errorf("mach service port not found")
	}

	ifAddrs := util.GetAllAddresses()
	sort.SliceStable(ports, func(i, j int) bool {
		ihost, iport, iscore, iok := scoreMachServiceAddress(ports[i].Address, ifAddrs)
		jhost, jport, jscore, jok := scoreMachServiceAddress(ports[j].Address, ifAddrs)

		if iok != jok {
			return iok
		}
		if iscore != jscore {
			return iscore < jscore
		}
		if ihost != jhost {
			return ihost < jhost
		}
		return iport < jport
	})

	for _, svc := range ports {
		host, port, _, ok := scoreMachServiceAddress(svc.Address, ifAddrs)
		if ok {
			return host, port, nil
		}
	}
	return "", 0, fmt.Errorf("mach service port invalid")
}

func scoreMachServiceAddress(addr string, ifAddrs []*util.InterfaceAddr) (string, int, int, bool) {
	u, err := url.Parse(addr)
	if err != nil {
		return "", 0, 0, false
	}
	if u.Host == "" {
		return "", 0, 0, false
	}

	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		return "", 0, 0, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, 0, false
	}

	return host, port, scoreMachHost(host, ifAddrs), true
}

func scoreMachHost(host string, ifAddrs []*util.InterfaceAddr) int {
	if host == "" {
		return 100
	}
	name := strings.ToLower(host)
	if name == "localhost" {
		return 90
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return 30
	}
	if ip.IsLoopback() {
		return 90
	}
	if ip.IsUnspecified() {
		return 95
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return 70
	}
	if !ip.IsGlobalUnicast() {
		return 80
	}

	score := 10
	if ip.To4() != nil {
		score = 0
	}
	if ip.IsPrivate() {
		score += 5
	}
	for _, ifAddr := range ifAddrs {
		if !ifAddr.IP.Equal(ip) {
			continue
		}
		if ifAddr.Flags&net.FlagUp == 0 {
			score += 20
		}
		if ifAddr.Flags&net.FlagLoopback != 0 {
			score += 80
		}
		if ifAddr.Flags&net.FlagPointToPoint != 0 {
			score += 10
		}
		break
	}
	return score
}

// getServicePorts returns service listener addresses.
//
// params:
//   - svc: service name filter; empty string returns all services
//
// return: service ports sorted by service and address
func (s *Server) getServicePorts(svc string) ([]*spi.ServicePort, error) {
	s.servicePortsLock.RLock()
	defer s.servicePortsLock.RUnlock()

	ports := []*spi.ServicePort{}
	for k, s := range s.servicePorts {
		if svc != "" {
			if strings.ToLower(svc) != k {
				continue
			}
		}
		ports = append(ports, s...)
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Service == ports[j].Service {
			return ports[i].Address < ports[j].Address
		}
		return ports[i].Service < ports[j].Service
	})
	if ports == nil {
		ports = []*spi.ServicePort{}
	}
	return ports, nil
}

// listShells returns registered shell definitions.
//
// params:
//
// return: shell definitions
func (s *Server) listShells(ctx context.Context) ([]*model.ShellDefinition, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	lst, err := s.models.GetAllShells(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	if lst == nil {
		return []*model.ShellDefinition{}, nil
	}
	return lst, nil
}

// copyShell copies a shell definition by identifier.
//
// params:
//   - srcId: source shell identifier
//
// return: copied shell definition
func (s *Server) copyShell(ctx context.Context, srcId string) (*model.ShellDefinition, error) {
	if srcId == "" {
		return nil, fmt.Errorf("source shell id not specified")
	}
	if s.models == nil {
		return nil, fmt.Errorf("shell provider not available")
	}
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	shell, err := s.models.CopyShell(ctx, scope, srcId)
	if err != nil {
		return nil, err
	}
	if shell == nil {
		return nil, fmt.Errorf("source shell not found")
	}
	return shell, nil
}

// updateShell updates a shell definition.
//
// params:
//   - shell: shell definition
//
// return: updated shell definition
func (s *Server) updateShell(ctx context.Context, shell *model.ShellDefinition) (*model.ShellDefinition, error) {
	if shell == nil {
		return nil, fmt.Errorf("shell definition not specified")
	}
	if len(shell.Label) > 16 {
		return nil, fmt.Errorf("name is too long, should be shorter than 16 characters")
	}
	if len(strings.TrimSpace(shell.Command)) == 0 {
		return nil, fmt.Errorf("command not specified")
	}
	if s.models == nil {
		return nil, fmt.Errorf("shell provider not available")
	}
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.models.SaveShell(ctx, scope, shell); err != nil {
		return nil, err
	}
	return shell, nil
}

// addShell adds a user shell definition.
//
// params:
//   - name: shell display name
//   - command: shell launch command
//
// return: created shell identifier
func (s *Server) addShell(ctx context.Context, name string, command string) (string, error) {
	def := &model.ShellDefinition{}
	if len(name) > 16 {
		return "", fmt.Errorf("name is too long, should be shorter than 16 characters")
	}
	def.Label = name
	def.Type = model.SHELL_TERM
	def.Attributes = &model.ShellAttributes{Removable: true, Cloneable: true, Editable: true}

	if len(strings.TrimSpace(command)) == 0 {
		return "", fmt.Errorf("command not specified")
	} else {
		def.Command = command
	}

	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return "", err
	}
	if err := s.models.SaveShell(ctx, scope, def); err != nil {
		return "", err
	}
	return def.Id, nil
}

// deleteShell removes a shell definition by identifier.
//
// params:
//   - id: shell identifier
//
// return: null on success
func (s *Server) deleteShell(ctx context.Context, id string) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	return s.models.RemoveShell(ctx, scope, id)
}

// getBridge returns bridge configuration by name.
//
// params:
//   - name: bridge name
//
// return: bridge information
func (s *Server) getBridge(ctx context.Context, name string) (*bridge.BridgeInfo, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rsp, err := s.bridgeSvc.GetBridge(ctx, scope, &bridge.GetBridgeRequest{
		Name: name,
	})
	if err != nil {
		return nil, err
	}
	if !rsp.Success {
		return nil, errors.New(rsp.Reason)
	}
	return rsp.Bridge, nil
}

// listBridges returns all bridge configurations.
//
// params:
//
// return: bridge list
func (s *Server) listBridges(ctx context.Context) ([]*bridge.BridgeInfo, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if rsp, err := s.bridgeSvc.ListBridge(ctx, scope); err != nil {
		return nil, err
	} else {
		if rsp.Bridges == nil {
			return []*bridge.BridgeInfo{}, nil
		}
		return rsp.Bridges, nil
	}
}

// addBridge creates a bridge configuration.
//
// params:
//   - name: bridge name
//   - typ: bridge type
//   - conn: bridge connection string
//
// return: null on success
func (s *Server) addBridge(ctx context.Context, name string, typ string, conn string) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.bridgeSvc.AddBridge(ctx, scope, &bridge.AddBridgeRequest{
		Name: name,
		Type: typ,
		Path: conn,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// deleteBridge removes a bridge configuration.
//
// params:
//   - name: bridge name
//
// return: null on success
func (s *Server) deleteBridge(ctx context.Context, name string) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}

	listRsp, err := s.subscriberSvc.List(ctx, scope)
	if err != nil {
		return err
	}

	subscribers := make([]string, 0)
	for _, definition := range listRsp.Subscribers {
		if strings.EqualFold(definition.Bridge, name) {
			subscribers = append(subscribers, definition.Name)
		}
	}

	if len(subscribers) == 1 {
		return fmt.Errorf("bridge %q has a subscriber, %s", name, subscribers[0])
	} else if len(subscribers) > 1 {
		return fmt.Errorf("bridge %q has subscribers, %s", name, strings.Join(subscribers, ","))
	}

	rsp, err := s.bridgeSvc.DelBridge(ctx, scope, &bridge.DelBridgeRequest{
		Name: name,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// testBridge tests bridge connectivity.
//
// params:
//   - name: bridge name
//
// return: true when the bridge test succeeds
func (s *Server) testBridge(ctx context.Context, name string) (bool, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return false, err
	}
	rsp, err := s.bridgeSvc.TestBridge(ctx, scope, &bridge.TestBridgeRequest{
		Name: name,
	})
	if err != nil {
		return false, err
	}
	if !rsp.Success {
		return false, errors.New(rsp.Reason)
	}
	return true, nil
}

type BridgeStats struct {
	InMsgs   uint64
	InBytes  uint64
	OutMsgs  uint64
	OutBytes uint64
	Inserted uint64
	Appended uint64
}

// statsBridge returns runtime statistics for a bridge.
//
// params:
//   - name: bridge name
//
// return: bridge statistics
func (s *Server) statsBridge(ctx context.Context, name string) (BridgeStats, error) {
	scope, err := modelUserScopeFromContext(ctx)
	ret := BridgeStats{}
	if err != nil {
		return ret, err
	}
	rsp, err := s.bridgeSvc.StatsBridge(ctx, scope, &bridge.StatsBridgeRequest{
		Name: name,
	})
	if err != nil {
		return ret, err
	}
	if !rsp.Success {
		return ret, errors.New(rsp.Reason)
	}
	ret.InMsgs = rsp.InMsgs
	ret.InBytes = rsp.InBytes
	ret.OutMsgs = rsp.OutMsgs
	ret.OutBytes = rsp.OutBytes
	ret.Inserted = rsp.Inserted
	ret.Appended = rsp.Appended
	return ret, nil
}

type BridgeExecResult struct {
	Reason         string
	LastInsertedId int64
	RowsAffected   int64
}

// execBridge executes a bridge SQL command.
//
// params:
//   - name: bridge name
//   - command: SQL statement for exec
//
// return: execution result
func (s *Server) execBridge(ctx context.Context, name string, command string) (BridgeExecResult, error) {
	scope, err := modelUserScopeFromContext(ctx)
	ret := BridgeExecResult{}
	if err != nil {
		return ret, err
	}
	rsp, err := s.bridgeSvc.Exec(ctx, scope, &bridge.ExecRequest{
		Name: name,
		Command: bridge.ExecCommand{
			SqlExec: &bridge.SqlRequest{
				SqlText: command,
			},
		},
	})
	if err != nil {
		return ret, err
	}
	if !rsp.Success {
		return ret, errors.New(rsp.Reason)
	}
	result := rsp.Result.SqlExecResult
	ret.Reason = rsp.Reason
	ret.LastInsertedId = result.LastInsertedId
	ret.RowsAffected = result.RowsAffected
	return ret, nil
}

type BridgeQueryResult struct {
	Handle  string
	Columns []BridgeQueryColumn
}

type BridgeQueryColumn struct {
	Name   string
	Type   string
	Size   int
	Length int
}

// queryBridge executes a bridge SQL query.
//
// params:
//   - name: bridge name
//   - query: SQL query statement
//
// return: query handle and column metadata
func (s *Server) queryBridge(ctx context.Context, name string, query string) (BridgeQueryResult, error) {
	scope, err := modelUserScopeFromContext(ctx)
	ret := BridgeQueryResult{}
	if err != nil {
		return ret, err
	}
	rsp, err := s.bridgeSvc.Exec(ctx, scope, &bridge.ExecRequest{
		Name: name,
		Command: bridge.ExecCommand{
			SqlQuery: &bridge.SqlRequest{
				SqlText: query,
			},
		},
	})
	if err != nil {
		return ret, err
	}
	if !rsp.Success {
		return ret, errors.New(rsp.Reason)
	}
	result := rsp.Result.SqlQueryResult
	ret.Handle = result.Handle
	for _, col := range result.Fields {
		ret.Columns = append(ret.Columns, BridgeQueryColumn{
			Name:   col.Name,
			Type:   col.Type,
			Size:   int(col.Size),
			Length: int(col.Length),
		})
	}
	return ret, nil
}

type BridgeQueryRow struct {
	HasNoRows bool
	Values    []interface{}
}

// fetchResultBridge fetches one row from a bridge query handle.
//
// params:
//   - handle: bridge query handle
//
// return: row data and end-of-result flag
func (s *Server) fetchResultBridge(handle string) (BridgeQueryRow, error) {
	ctx := context.Background()
	rsp, err := s.bridgeSvc.SqlQueryResultFetch(ctx, &bridge.SqlQueryResult{
		Handle: handle,
	})
	ret := BridgeQueryRow{}
	if err != nil {
		return ret, err
	}
	if !rsp.Success {
		return ret, errors.New(rsp.Reason)
	}

	ret.HasNoRows = rsp.HasNoRows
	ret.Values = rsp.Values
	return ret, nil
}

// closeResultBridge closes a bridge query handle.
//
// params:
//   - handle: bridge query handle
//
// return: null on success
func (s *Server) closeResultBridge(handle string) error {
	ctx := context.Background()
	rsp, err := s.bridgeSvc.SqlQueryResultClose(ctx, &bridge.SqlQueryResult{
		Handle: handle,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// listKeys returns server-managed key pairs.
//
// params:
//
// return: key information list
func (s *Server) listKeys(ctx context.Context) ([]*KeyInfo, error) {
	if s.models == nil {
		return nil, errors.New("model provider is not available")
	}
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	definitions, err := s.models.GetAllX509Certs(ctx, scope)
	if err != nil {
		return nil, err
	}
	result := make([]*KeyInfo, 0, len(definitions))
	for index, definition := range definitions {
		result = append(result, &KeyInfo{Idx: index, Id: definition.Id, Name: definition.Name, NotBefore: definition.NotBefore.Unix(), NotAfter: definition.NotAfter.Unix()})
	}
	return result, nil
}

// genKey generates a new key pair and returns the key information.
// It returns the key information including the management id, name (CommonName),
// certificate, and private key if successful.
//
// params:
//   - name: the CommonName for the key pair, must be alphanumeric and can include _.@-;
//     duplicates across owners (or reissued certificates) are allowed
//   - typ: the type of key to generate, must be RSA or ECDSA
//   - notBefore: the start time of the key's validity period in Unix timestamp (sec.)
//     if not specified or 0, the current time will be used
//   - notAfter: the end time of the key's validity period in Unix timestamp (sec.)
//     if not specified or 0, the default period of 10 years will be used
//   - store: whether to store the key pair in the server's key store
//
// return: the generated key information
//   - "id": the management id of the key pair (0 when store is false)
//   - "name": the CommonName of the key pair
//   - "certificate": the certificate of the key pair
//   - "key": the private key of the key pair
//   - "serverKey": the server's certificate (if store is true)
//   - "zip": a zip archive containing the key pair and server certificate (if store is true)
func (s *Server) genKey(ctx context.Context, name string, typ string, notBefore int64, notAfter int64, store bool) (any, error) {
	name = strings.ToLower(name)
	pass, _ := regexp.MatchString("[a-z][a-z0-9_.@-]+", name)
	if !pass {
		return nil, fmt.Errorf("name contains invalid letter, use only alphnum and _.@-")
	}
	typ = strings.ToLower(typ)
	if !strings.HasPrefix(typ, "rsa") && !strings.HasPrefix(typ, "ec") {
		return nil, fmt.Errorf("type should be RSA or ECDSA")
	}
	if notBefore == 0 {
		notBefore = time.Now().Unix()
	}
	if notAfter == 0 {
		notAfter = notBefore + 10*365*24*60*60 // 10 years in seconds
	}
	rsp, err := s.GenKey(ctx, &GenKeyRequest{
		Name:      name,
		Type:      typ,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		NotStore:  !store,
	})
	if err != nil {
		return nil, err
	}
	if !rsp.Success {
		return nil, errors.New(rsp.Reason)
	}
	ret := map[string]any{
		"id":          rsp.Id,
		"name":        rsp.Name,
		"certificate": rsp.Certificate,
		"key":         rsp.Key,
	}
	if store {
		serverKey, err := s.ServerKey(ctx, nil)
		if err != nil {
			return nil, err
		}
		if !serverKey.Success {
			return nil, errors.New(serverKey.Reason)
		}
		buf, err := archiveGeneratedKey(name, rsp, serverKey.Certificate)
		if err != nil {
			return nil, err
		}
		ret["serverKey"] = serverKey.Certificate
		ret["zip"] = buf
	}
	return ret, nil
}

func archiveGeneratedKey(name string, rsp *GenKeyResponse, serverCert string) ([]byte, error) {
	buf := new(bytes.Buffer)
	zipWriter := zip.NewWriter(buf)

	var files = []struct {
		Name, Body string
	}{
		{"server.pem", serverCert},
		{name + "_cert.pem", rsp.Certificate},
		{name + "_key.pem", rsp.Key},
	}

	for _, file := range files {
		f, err := zipWriter.CreateHeader(&zip.FileHeader{
			Name:     file.Name,
			Modified: time.Now().UTC(),
		})
		if err != nil {
			return nil, err
		}
		_, err = f.Write([]byte(file.Body))
		if err != nil {
			return nil, err
		}
	}

	if err := zipWriter.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// deleteKey deletes a key pair from the server key store.
//
// params:
//   - id: management id of the key pair, as returned by key.list/key.generate
//
// return: null on success
func (s *Server) deleteKey(ctx context.Context, id int64) error {
	rsp, err := s.DelKey(ctx, &DelKeyRequest{
		Id: id,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// getServerCertificate returns the server certificate in the specified format.
//
// params:
//   - format: certificate format, either "pem" or "der" (default is "pem")
//
// return: server certificate text in PEM format, or base64 encoded binary DER format if requested
func (s *Server) getServerCertificate(ctx context.Context, format string) (string, error) {
	rsp, err := s.ServerKey(ctx, &ServerKeyRequest{Format: format})
	if err != nil {
		return "", err
	}
	if !rsp.Success {
		return "", errors.New(rsp.Reason)
	}
	return rsp.Certificate, nil
}

// listTimers returns all timer schedules.
// lastError and lastErrorAt describe the most recent failure, including when
// the timer remains running, and are retained after successful executions.
//
// params:
//
// return: timer schedule list
func (s *Server) listTimers(ctx context.Context) ([]*timer.Info, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rsp, err := s.timerSvc.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	if len(rsp.Timers) == 0 {
		return []*timer.Info{}, nil
	}
	return rsp.Timers, nil
}

// getTimer returns a timer schedule by ID.
// lastError and lastErrorAt describe the most recent failure.
//
// params:
//   - id: timer ID
//
// return: timer schedule
func (s *Server) getTimer(ctx context.Context, id int64) (*timer.Info, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rsp, err := s.timerSvc.Get(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	if !rsp.Success {
		return nil, errors.New(rsp.Reason)
	}
	return rsp.Timer, nil
}

// deleteTimer removes a timer schedule by ID.
//
// params:
//   - id: timer ID
//
// return: null on success
func (s *Server) deleteTimer(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.timerSvc.Delete(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// startTimer starts a timer schedule by ID.
//
// params:
//   - id: timer ID
//
// return: null on success
func (s *Server) startTimer(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.timerSvc.StartTimer(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// stopTimer stops a timer schedule by ID.
//
// params:
//   - id: timer ID
//
// return: null on success
func (s *Server) stopTimer(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.timerSvc.StopTimer(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// listSubscribers returns all subscriber schedules.
//
// params:
//
// return: subscriber schedule list
func (s *Server) listSubscribers(ctx context.Context) ([]*subscriber.Info, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rsp, err := s.subscriberSvc.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	if len(rsp.Subscribers) == 0 {
		return []*subscriber.Info{}, nil
	}
	return rsp.Subscribers, nil
}

// getSubscriber returns a subscriber schedule by ID.
//
// params:
//   - id: subscriber ID
//
// return: subscriber schedule
func (s *Server) getSubscriber(ctx context.Context, id int64) (*subscriber.Info, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rsp, err := s.subscriberSvc.Get(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	if !rsp.Success {
		return nil, errors.New(rsp.Reason)
	}
	return rsp.Subscriber, nil
}

// deleteSubscriber removes a subscriber schedule by ID.
//
// params:
//   - id: subscriber ID
//
// return: null on success
func (s *Server) deleteSubscriber(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.subscriberSvc.Delete(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// startSubscriber starts a subscriber schedule by ID.
//
// params:
//   - id: subscriber ID
//
// return: null on success
func (s *Server) startSubscriber(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.subscriberSvc.StartSubscriber(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// stopSubscriber stops a subscriber schedule by ID.
//
// params:
//   - id: subscriber ID
//
// return: null on success
func (s *Server) stopSubscriber(ctx context.Context, id int64) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.subscriberSvc.StopSubscriber(ctx, scope, id)
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

type addTimerRequest struct {
	Name            string `json:"name"`
	Spec            string `json:"spec"`
	Command         string `json:"command"`
	AutoStart       bool   `json:"autoStart,omitempty"`
	ContinueOnError *bool  `json:"continueOnError,omitempty"`
}

// addTimer creates a timer schedule and returns its ID.
// When continueOnError is true, task failures are recorded and the timer
// remains scheduled. The default is true.
//
// params:
//   - req: timer schedule request
//
// return: created timer ID
func (s *Server) addTimer(ctx context.Context, req addTimerRequest) (int64, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return 0, err
	}
	rsp, err := s.timerSvc.Add(ctx, scope, &timer.AddRequest{
		Name:            strings.ToLower(req.Name),
		AutoStart:       req.AutoStart,
		ContinueOnError: req.ContinueOnError,
		Schedule:        req.Spec,
		Task:            req.Command,
		ExecUser:        scope.User,
	})
	if err != nil {
		return 0, err
	}
	if !rsp.Success {
		return 0, errors.New(rsp.Reason)
	}
	return rsp.Id, nil
}

type subscriberMqttRequest struct {
	Topic string `json:"topic"`
	QoS   int32  `json:"qos,omitempty"`
}

type subscriberNatsRequest struct {
	Subject string `json:"subject"`
	Queue   string `json:"queue,omitempty"`
	Stream  string `json:"stream,omitempty"`
}

type addSubscriberRequest struct {
	Name      string                 `json:"name"`
	Bridge    string                 `json:"bridge"`
	Command   string                 `json:"command"`
	AutoStart bool                   `json:"autoStart,omitempty"`
	MQTT      *subscriberMqttRequest `json:"mqtt,omitempty"`
	NATS      *subscriberNatsRequest `json:"nats,omitempty"`
}

func (req addSubscriberRequest) triggerOptions() (topic string, qos int32, queue string, stream string, err error) {
	return subscriberTriggerOptions(req.MQTT, req.NATS)
}

// addSubscriber creates a subscriber schedule and returns its ID.
//
// params:
//   - req: subscriber schedule request with protocol-specific options
//
// return: created subscriber ID
func (s *Server) addSubscriber(ctx context.Context, req addSubscriberRequest) (int64, error) {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return 0, err
	}
	topic, qos, queue, stream, err := req.triggerOptions()
	if err != nil {
		return 0, err
	}
	rsp, err := s.subscriberSvc.Add(ctx, scope, &subscriber.AddRequest{
		Name:       strings.ToLower(req.Name),
		AutoStart:  req.AutoStart,
		Task:       req.Command,
		Bridge:     req.Bridge,
		Topic:      topic,
		QoS:        qos,
		QueueName:  queue,
		StreamName: stream,
		ExecUser:   scope.User,
	})
	if err != nil {
		return 0, err
	}
	if !rsp.Success {
		return 0, errors.New(rsp.Reason)
	}
	return rsp.Id, nil
}

type updateTimerRequest struct {
	Id              int64  `json:"id"`
	AutoStart       bool   `json:"autoStart,omitempty"`
	ContinueOnError *bool  `json:"continueOnError,omitempty"`
	Spec            string `json:"spec"`
	Command         string `json:"command"`
}

type updateSubscriberRequest struct {
	Id        int64                  `json:"id"`
	AutoStart bool                   `json:"autoStart,omitempty"`
	Command   string                 `json:"command"`
	Bridge    string                 `json:"bridge"`
	MQTT      *subscriberMqttRequest `json:"mqtt,omitempty"`
	NATS      *subscriberNatsRequest `json:"nats,omitempty"`
}

func (req updateSubscriberRequest) triggerOptions() (topic string, qos int32, queue string, stream string, err error) {
	return subscriberTriggerOptions(req.MQTT, req.NATS)
}

func subscriberTriggerOptions(mqtt *subscriberMqttRequest, nats *subscriberNatsRequest) (topic string, qos int32, queue string, stream string, err error) {
	if mqtt != nil && nats != nil {
		return "", 0, "", "", errors.New("mqtt and nats options are mutually exclusive")
	}
	if mqtt != nil {
		return mqtt.Topic, mqtt.QoS, "", "", nil
	}
	if nats != nil {
		return nats.Subject, 0, nats.Queue, nats.Stream, nil
	}
	return "", 0, "", "", nil
}

// updateSubscriber updates a subscriber schedule by ID.
func (s *Server) updateSubscriber(ctx context.Context, req updateSubscriberRequest) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	topic, qos, queue, stream, err := req.triggerOptions()
	if err != nil {
		return err
	}
	rsp, err := s.subscriberSvc.Update(ctx, scope, &subscriber.UpdateRequest{
		Id:         req.Id,
		AutoStart:  req.AutoStart,
		Task:       req.Command,
		Bridge:     req.Bridge,
		Topic:      topic,
		QoS:        qos,
		QueueName:  queue,
		StreamName: stream,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// updateTimer updates an existing timer schedule by ID.
// Omitting continueOnError preserves its existing value.
//
// params:
//   - req: timer schedule update request
//
// return: null on success
func (s *Server) updateTimer(ctx context.Context, req updateTimerRequest) error {
	scope, err := modelUserScopeFromContext(ctx)
	if err != nil {
		return err
	}
	rsp, err := s.timerSvc.Update(ctx, scope, &timer.UpdateRequest{
		Id:              req.Id,
		AutoStart:       req.AutoStart,
		ContinueOnError: req.ContinueOnError,
		Schedule:        req.Spec,
		Task:            req.Command,
	})
	if err != nil {
		return err
	}
	if !rsp.Success {
		return errors.New(rsp.Reason)
	}
	return nil
}

// setHttpDebug updates and returns HTTP debug settings.
//
// params:
//   - m: debug setting map with enable and logLatency keys
//
// return: normalized debug setting map
func (s *Server) setHttpDebug(ctx context.Context, m map[string]any) (map[string]any, error) {
	enableAny, hasEnable := m["enable"]
	latencyAny, hasLatency := m["logLatency"]

	if hasEnable || hasLatency {
		enableBool, ok := enableAny.(bool)
		if !ok {
			return nil, fmt.Errorf("enable should be boolean")
		}
		latencyStr, ok := latencyAny.(string)
		if !ok {
			return nil, fmt.Errorf("logLatency should be duration")
		}
		latency := time.Duration(-1)
		if d, err := time.ParseDuration(latencyStr); err == nil {
			latency = d
		}
		s.httpd.SetDebugMode(enableBool, latency)
	}

	debugEnabled, debugLatency := s.httpd.DebugMode()
	m["enable"] = debugEnabled
	m["logLatency"] = fmt.Sprintf("%v", debugLatency)

	return m, nil
}

// listSessions returns active server sessions.
//
// params:
//
// return: session list
func (s *Server) listSessions(ctx context.Context) ([]*Session, error) {
	return nil, fmt.Errorf("listSessions not supported")
}

// killSession terminates a session.
//
// params:
//   - id: session identifier
//   - force: whether to force termination
//
// return: null on success
func (s *Server) killSession(ctx context.Context, id string, force bool) error {
	return fmt.Errorf("killSession not supported")
}

// statSession returns session statistics.
//
// params:
//   - reset: whether to reset accumulated stats
//
// return: session statistics
func (s *Server) statSession(ctx context.Context, reset bool) (*SessionStats, error) {
	pool, err := spi.DefaultPool()
	if err != nil {
		return nil, err
	}
	if pool == nil {
		return nil, fmt.Errorf("session pool not available")
	}
	stat := pool.Stats()
	waitAvg := time.Duration(0)
	if stat.WaitCount > 0 {
		waitAvg = stat.WaitDuration / time.Duration(stat.WaitCount)
	}
	ret := &SessionStats{
		MaxOpenConnections: stat.MaxOpenConnections,
		OpenConnections:    stat.OpenConnections,
		InUse:              stat.InUse,
		Idle:               stat.Idle,
		WaitCount:          stat.WaitCount,
		WaitAvgDuration:    waitAvg.String(),
		MaxIdleClosed:      stat.MaxIdleClosed,
		MaxIdleTimeClosed:  stat.MaxIdleTimeClosed,
		MaxLifetimeClosed:  stat.MaxLifetimeClosed,
	}
	return ret, nil
}

type SessionStats struct {
	// Maximum number of open connections to the database.
	MaxOpenConnections int `json:"maxOpenConnections"`

	// Pool Status
	OpenConnections int `json:"openConnections"` // The number of established connections both in use and idle.
	InUse           int `json:"inUse"`           // The number of connections currently in use.
	Idle            int `json:"idle"`            // The number of idle connections.

	// Counters
	WaitCount         int64  `json:"waitCount"`         // The total number of connections waited for.
	WaitAvgDuration   string `json:"waitAvgDuration"`   // The average time blocked waiting for a new connection.
	MaxIdleClosed     int64  `json:"maxIdleClosed"`     // The total number of connections closed due to SetMaxIdleConns.
	MaxIdleTimeClosed int64  `json:"maxIdleTimeClosed"` // The total number of connections closed due to SetConnMaxIdleTime.
	MaxLifetimeClosed int64  `json:"maxLifetimeClosed"` // The total number of connections closed due to SetConnMaxLifetime.
}

type SessionLimit struct {
	MaxOpenConn     int    `json:"maxOpenConn"`
	MaxIdleConn     int    `json:"maxIdleConn"`
	ConnMaxIdleTime string `json:"connMaxIdleTime"`
	ConnMaxLifetime string `json:"connMaxLifetime"`
}

// getSessionLimit returns session pool limit settings.
//
// params:
//
// return: session limit information
func (s *Server) getSessionLimit(ctx context.Context) (*SessionLimit, error) {
	ret := &SessionLimit{}
	if pool, err := spi.DefaultPool(); err == nil && pool != nil {
		ret.MaxOpenConn = s.MaxOpenConn
		ret.MaxIdleConn = s.MaxIdleConn
		ret.ConnMaxIdleTime = s.ConnMaxIdleTime.String()
		ret.ConnMaxLifetime = s.ConnMaxLifetime.String()
	}
	return ret, nil
}

// setSessionLimit updates session pool limit settings.
//
// params:
//   - m: limit setting map with the following keys:
//   - m.maxOpenConn: maximum number of open connections
//   - m.maxIdleConn: maximum number of idle connections
//   - m.connMaxIdleTime: maximum idle time for connections (duration string)
//   - m.connMaxLifetime: maximum lifetime for connections (duration string)
//
// return: null on success
func (s *Server) setSessionLimit(ctx context.Context, m map[string]any) error {
	pool, err := spi.DefaultPool()
	if err != nil {
		return err
	}
	if pool == nil {
		return fmt.Errorf("session pool not available")
	}
	if v, ok := m["maxOpenConn"]; ok {
		if vi, ok := v.(float64); ok {
			s.MaxOpenConn = int(vi)
			pool.SetMaxOpenConns(int(vi))
		}
	}
	if v, ok := m["maxIdleConn"]; ok {
		if vi, ok := v.(float64); ok {
			s.MaxIdleConn = int(vi)
			pool.SetMaxIdleConns(int(vi))
		}
	}
	if v, ok := m["connMaxIdleTime"]; ok {
		if vi, ok := v.(string); ok {
			if d, err := time.ParseDuration(vi); err == nil {
				s.ConnMaxIdleTime = d
				pool.SetConnMaxIdleTime(d)
			}
		}
	}
	if v, ok := m["connMaxLifetime"]; ok {
		if vi, ok := v.(string); ok {
			if d, err := time.ParseDuration(vi); err == nil {
				s.ConnMaxLifetime = d
				pool.SetConnMaxLifetime(d)
			}
		}
	}
	return nil
}

// splitSqlStatements splits SQL text into executable statements.
//
// params:
//   - content: SQL script text
//
// return: parsed SQL statements array, each statement contains the following fields:
//   - text: the original SQL statement text
//   - beginLine: the line number where the statement starts
//   - endLine: the line number where the statement ends
//   - isComment: whether the statement is a comment
//   - stmtType: lower-case SQL statement type derived from statement text (e.g. select, update, drop)
//   - env: scoped environment, if any, for the statement; it MAY contain the following fields:
//   - env.error: error message if the statement has an error
//   - env.bridge: bridge name if the statement is executed in a bridge context
func (s *Server) splitSqlStatements(ctx context.Context, content string) ([]*util.SqlStatement, error) {
	statements, err := util.SplitSqlStatements(strings.NewReader(content))
	if err != nil {
		return nil, err
	}
	return statements, nil
}

// splitHttpStatements splits HTTP script text into executable statements.
// It parses multiple HTTP statements from the given content, each statement is separated by at least three continuous '#' characters.
//
// params:
//   - content: HTTP script text
//
// return: parsed HTTP statements array, each statement contains the following fields:
//   - text: the original HTTP statement text
//   - beginLine: the line number where the statement starts
//   - endLine: the line number where the statement ends
func (s *Server) splitHttpStatements(ctx context.Context, content string) ([]*util.HttpStatement, error) {
	statements, err := util.SplitHttpStatements(strings.NewReader(content))
	if err != nil {
		return nil, err
	}
	return statements, nil
}

func (s *Server) ServerPrivateKeyPath() string {
	return filepath.Join(s.certDirPath, "machbase_key.pem")
}

func (s *Server) ServerPublicKeyPath() string {
	return filepath.Join(s.certDirPath, "machbase_pub.pem")
}

func (s *Server) ServerCertificatePath() string {
	return filepath.Join(s.certDirPath, "machbase_cert.pem")
}

func (s *Server) ServerCertificate() (*x509.Certificate, error) {
	buff, err := os.ReadFile(s.ServerCertificatePath())
	if err != nil {
		return nil, err
	}

	block, _ := pem.Decode(buff)
	return x509.ParseCertificate(block.Bytes)
}

type AuthorizedSshKey struct {
	KeyType     string
	Key         string
	Fingerprint string
	Comment     string
}

func (s *Server) checkListenPort(address string) error {
	if !strings.HasPrefix(address, "tcp://") {
		return nil
	}
	ln, err := net.Listen("tcp", strings.TrimPrefix(address, "tcp://"))
	if err != nil {
		return err
	}
	err = ln.Close()
	if err != nil {
		return err
	}
	return nil
}

func (s *Server) ServerPrivateKey() (crypto.PrivateKey, error) {
	buff, err := os.ReadFile(s.ServerPrivateKeyPath())
	if err != nil {
		return nil, err
	}

	block, _ := pem.Decode(buff)
	priKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	return priKey, nil
}

type UserAuthKeyInfo struct {
	KeyID       int
	UserName    string
	KeyAlgo     string
	KeyParam    string
	Activated   int
	ValidAfter  string
	ValidBefore string
	Comment     string
	PubKey      string
}

// getUserAuthKeys returns all auth keys of the user, it returns empty slice if no auth key exists
// if the parameter "user" is empty, it returns all auth keys of all users
func getUserAuthKeys(ctx context.Context, conn *sql.Conn, user string) ([]*UserAuthKeyInfo, error) {
	query := `SELECT
		KEY_ID,
		USER_NAME,
		KEY_ALGO,
		KEY_PARAM,
		ACTIVATED,
		VALID_AFTER,
		VALID_BEFORE,
		COMMENT,
		PUBKEY
	FROM
		V$USER_AUTH_KEYS`
	var rows *sql.Rows
	var err error
	if user == "" {
		rows, err = conn.QueryContext(ctx, query)
	} else {
		rows, err = conn.QueryContext(ctx, query+` WHERE USER_NAME=?`, strings.ToUpper(user))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []*UserAuthKeyInfo
	for rows.Next() {
		var nfo UserAuthKeyInfo
		var comment sql.NullString
		if err := rows.Scan(&nfo.KeyID, &nfo.UserName, &nfo.KeyAlgo, &nfo.KeyParam, &nfo.Activated, &nfo.ValidAfter, &nfo.ValidBefore, &comment, &nfo.PubKey); err != nil {
			return nil, err
		}
		if comment.Valid {
			nfo.Comment = comment.String
		}
		list = append(list, &nfo)
	}
	return list, nil
}

func selectUserAuthKey(ctx context.Context, conn *sql.Conn, user string, pubPem string) (*UserAuthKeyInfo, error) {
	row := conn.QueryRowContext(ctx, `SELECT
		KEY_ID,
		USER_NAME,
		KEY_ALGO,
		KEY_PARAM,
		ACTIVATED,
		VALID_AFTER,
		VALID_BEFORE,
		COMMENT,
		PUBKEY
	FROM
		V$USER_AUTH_KEYS
	WHERE
		USER_NAME=?
	AND PUBKEY=?`,
		strings.ToUpper(user), strings.TrimSpace(pubPem))
	if row.Err() != nil {
		return nil, row.Err()
	}
	var nfo UserAuthKeyInfo
	if err := row.Scan(&nfo.KeyID, &nfo.UserName, &nfo.KeyAlgo, &nfo.KeyParam, &nfo.Activated, &nfo.ValidAfter, &nfo.ValidBefore, &nfo.Comment, &nfo.PubKey); err != nil {
		return nil, err
	}
	return &nfo, nil
}

func getUserAuthKeyAPI(ctx context.Context, conn *machsvr.Conn, user string, pubPem string) (*UserAuthKeyInfo, error) {
	row := conn.QueryRow(ctx, `SELECT
		KEY_ID,
		USER_NAME,
		KEY_ALGO,
		KEY_PARAM,
		ACTIVATED,
		VALID_AFTER,
		VALID_BEFORE,
		COMMENT,
		PUBKEY
	FROM
		V$USER_AUTH_KEYS
	WHERE
		USER_NAME=?
	AND PUBKEY=?`,
		strings.ToUpper(user), strings.TrimSpace(pubPem))
	if row.Err() != nil {
		return nil, row.Err()
	}
	var nfo UserAuthKeyInfo
	if err := row.Scan(&nfo.KeyID, &nfo.UserName, &nfo.KeyAlgo, &nfo.KeyParam, &nfo.Activated, &nfo.ValidAfter, &nfo.ValidBefore, &nfo.Comment, &nfo.PubKey); err != nil {
		return nil, err
	}
	return &nfo, nil
}

func getUserAuthKey(ctx context.Context, conn *sql.Conn, user string, pubPem string) (*UserAuthKeyInfo, error) {
	row := conn.QueryRowContext(ctx, `SELECT
		KEY_ID,
		USER_NAME,
		KEY_ALGO,
		KEY_PARAM,
		ACTIVATED,
		VALID_AFTER,
		VALID_BEFORE,
		COMMENT,
		PUBKEY
	FROM
		V$USER_AUTH_KEYS
	WHERE
		USER_NAME=?
	AND PUBKEY=?`,
		strings.ToUpper(user), strings.TrimSpace(pubPem))
	if row.Err() != nil {
		return nil, row.Err()
	}
	var nfo UserAuthKeyInfo
	if err := row.Scan(&nfo.KeyID, &nfo.UserName, &nfo.KeyAlgo, &nfo.KeyParam, &nfo.Activated, &nfo.ValidAfter, &nfo.ValidBefore, &nfo.Comment, &nfo.PubKey); err != nil {
		return nil, err
	}
	return &nfo, nil
}

func dropUserAuthKey(ctx context.Context, conn *sql.Conn, user string, keyId int) error {
	_, err := conn.ExecContext(ctx,
		fmt.Sprintf("ALTER USER %s DROP AUTH KEY ID %d", user, keyId),
	)
	return err
}

func registerUserAuthKey(ctx context.Context, conn *machsvr.Conn, user string, pubPem string, comment string) error {
	// 30 years later
	user = strings.ToUpper(user)
	pubPem = strings.TrimSpace(pubPem)
	comment = strings.ReplaceAll(comment, "'", "''")

	validBefore := time.Now().Add(time.Hour * 24 * 365 * 30).Format("2006-01-02")
	result := conn.Exec(ctx,
		fmt.Sprintf("ALTER USER %s ADD AUTH KEY (KEY = '%s', VALID_BEFORE = '%s', COMMENT = '%s')",
			user, pubPem, validBefore, comment))
	return result.Err()
}

func registerUserAuthKeySql(ctx context.Context, conn *sql.Conn, user string, pubPem string, comment string) error {
	// 30 years later
	user = strings.ToUpper(user)
	pubPem = strings.TrimSpace(pubPem)
	comment = strings.ReplaceAll(comment, "'", "''")

	validBefore := time.Now().Add(time.Hour * 24 * 365 * 30).Format("2006-01-02")
	_, err := conn.ExecContext(ctx,
		fmt.Sprintf("ALTER USER %s ADD AUTH KEY (KEY = '%s', VALID_BEFORE = '%s', COMMENT = '%s')",
			user, pubPem, validBefore, comment))
	return err
}

func activateUserAuthKey(ctx context.Context, conn *machsvr.Conn, user string, keyId int) error {
	result := conn.Exec(ctx,
		fmt.Sprintf("ALTER USER %s ACTIVATE AUTH KEY ID %d", user, keyId),
	)
	return result.Err()
}

func activateUserAuthKeySql(ctx context.Context, conn *sql.Conn, user string, keyId int) error {
	_, err := conn.ExecContext(ctx,
		fmt.Sprintf("ALTER USER %s ACTIVATE AUTH KEY ID %d", user, keyId),
	)
	return err
}

func (s *Server) registerServerKeys(ctx context.Context, conn *machsvr.Conn) error {
	// server's public key in pem
	pubFile := s.ServerPublicKeyPath()
	pubPemStr := ""
	if pubBytes, err := os.ReadFile(pubFile); err == nil {
		pubPemStr = strings.TrimSpace(string(pubBytes))
	} else {
		return fmt.Errorf("failed to read server public key: %s", err.Error())
	}
	user := "SYS"
	nfo, err := getUserAuthKeyAPI(ctx, conn, user, pubPemStr)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		// other error
		return err
	}
	// pubkey not found, add new authkey
	if err := registerUserAuthKey(ctx, conn, user, pubPemStr, "**DO NOT DELETE** machbase-neo server key"); err != nil {
		return err
	}
	// get authkey info again after registration
	nfo, err = getUserAuthKeyAPI(ctx, conn, user, pubPemStr)
	if err != nil {
		return err
	}
	// activate authkey
	if err := activateUserAuthKey(ctx, conn, user, nfo.KeyID); err != nil {
		return err
	}
	// get authkey info again after activation
	nfo, err = getUserAuthKeyAPI(ctx, conn, user, pubPemStr)
	if err != nil {
		return err
	}
	return nil
}

func (s *Server) registerServerKeysSql(ctx context.Context, conn *sql.Conn) error {
	// server's public key in pem
	pubFile := s.ServerPublicKeyPath()
	pubPemStr := ""
	if pubBytes, err := os.ReadFile(pubFile); err == nil {
		pubPemStr = strings.TrimSpace(string(pubBytes))
	} else {
		return fmt.Errorf("failed to read server public key: %s", err.Error())
	}
	user := "SYS"
	nfo, err := getUserAuthKey(ctx, conn, user, pubPemStr)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		// other error
		return err
	}
	// pubkey not found, add new authkey
	if err := registerUserAuthKeySql(ctx, conn, user, pubPemStr, "**DO NOT DELETE** machbase-neo server key"); err != nil {
		return err
	}
	// get authkey info again after registration
	nfo, err = getUserAuthKey(ctx, conn, user, pubPemStr)
	if err != nil {
		return err
	}
	// activate authkey
	if err := activateUserAuthKeySql(ctx, conn, user, nfo.KeyID); err != nil {
		return err
	}
	// get authkey info again after activation
	nfo, err = getUserAuthKey(ctx, conn, user, pubPemStr)
	if err != nil {
		return err
	}
	return nil
}

const authorized_ssh_keys = "ssh_keys"

func (s *Server) migrateAuthorizedSshKeys(ctx context.Context, conn *sql.Conn, user string) error {
	// migrate existing "authroized_keys/ssh_keys" to database auth keys
	file, err := os.OpenFile(filepath.Join(s.authorizedKeysDir, authorized_ssh_keys), os.O_RDONLY, 0600)
	if err != nil {
		return nil
	}

	reader := bufio.NewReader(file)
	var line string
	var parts = []string{}
	for {
		part, isPrefix, err := reader.ReadLine()
		if err != nil {
			if err == io.EOF {
				break
			}
			continue
		}
		parts = append(parts, string(part))
		if isPrefix {
			continue
		}
		line = strings.Join(parts, "")
		parts = parts[:0]

		// convert ssh public key to pem format, and register to database auth keys
		pubKey, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		pubPem, err := ConvertSshPublicKeyToPem(pubKey)
		if err != nil {
			continue
		}
		if err := registerUserAuthKeySql(ctx, conn, user, pubPem, comment); err != nil {
			continue
		}
	}
	file.Close()
	os.Remove(filepath.Join(s.authorizedKeysDir, authorized_ssh_keys))
	return nil
}

func (s *Server) mkKeysIfNotExists() error {
	priPath := s.ServerPrivateKeyPath()
	pubPath := s.ServerPublicKeyPath()
	certPath := s.ServerCertificatePath()

	needGen := false

	if _, err := os.Stat(priPath); err != nil {
		needGen = true
	}
	if _, err := os.Stat(pubPath); err != nil {
		needGen = true
	}
	if _, err := os.Stat(certPath); err != nil {
		needGen = true
	}

	if !needGen {
		return nil
	}

	ec := NewEllipticCurveP256()
	pri, pub, err := ec.GenerateKeys()
	if err != nil {
		return err
	}

	priPem, err := ec.EncodePrivate(pri)
	if err != nil {
		return fmt.Errorf("private key encoder, %s", err.Error())
	}

	pubPem, err := ec.EncodePublic(pub)
	if err != nil {
		return fmt.Errorf("public key encoder, %s", err.Error())
	}

	certBytes, err := GenerateServerCertificate(pri, pub)
	if err != nil {
		return fmt.Errorf("certificate encoder, %s", err.Error())
	}

	if err := os.WriteFile(priPath, []byte(priPem), 0600); err != nil {
		return fmt.Errorf("private key writer, %s", err.Error())
	}
	if err := os.WriteFile(pubPath, []byte(pubPem), 0644); err != nil {
		return fmt.Errorf("public key writer, %s", err.Error())
	}
	if err := os.WriteFile(certPath, certBytes, 0644); err != nil {
		return fmt.Errorf("certificate writer, %s", err.Error())
	}

	return nil
}

func mkDirIfNotExists(path string) error {
	return mkDirIfNotExistsMode(path, 0755)
}

func mkDirIfNotExistsMode(path string, mode fs.FileMode) error {
	_, err := os.Stat(path)
	if err != nil && os.IsNotExist(err) {
		if err := os.Mkdir(path, mode); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return nil
}

// ////////////////////////////////
// implements AuthServer interface

var _ AuthServer = (*Server)(nil)

func (s *Server) ValidateClientToken(ctx context.Context, token string) (string, bool, error) {
	if s.apiTokenVerifier == nil {
		return "", false, errors.New("api token verifier is not available")
	}
	return s.apiTokenVerifier.Verify(ctx, token)
}

// clientId is unused: certificates are looked up by their unique CERT_HASH, not by CN.
func (s *Server) ValidateClientCertificate(_ string, certHash string) (bool, error) {
	if s.x509CertVerifier == nil {
		return false, errors.New("x509 certificate verifier is not available")
	}
	return s.x509CertVerifier.Validate(context.Background(), certHash)
}

func ConvertSshPublicKeyToPem(publicKey ssh.PublicKey) (string, error) {
	cryptoPublicKey, ok := publicKey.(ssh.CryptoPublicKey)
	if !ok {
		return "", fmt.Errorf("ssh public key does not expose crypto public key")
	}
	publicKeyBytes, err := x509.MarshalPKIXPublicKey(cryptoPublicKey.CryptoPublicKey())
	if err != nil {
		return "", err
	}
	pubPemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: publicKeyBytes,
	})
	pubPemStr := strings.TrimSpace(string(pubPemBytes))
	return pubPemStr, nil
}

func (s *Server) ValidateUserPublicKey(ctx context.Context, user string, publicKey ssh.PublicKey) (bool, error) {
	// find the matched key from database, v$user_auth_keys.
	conn, err := spi.Connect(ctx, "sys")
	if err != nil {
		s.log.Warnf("db server key auth fail, %s", err.Error())
		return false, err
	}
	defer conn.Close()

	pubPemStr, err := ConvertSshPublicKeyToPem(publicKey)
	if err != nil {
		s.log.Warnf("db %q public key to pem, %s", user, err.Error())
		return false, err
	}

	nfo, err := selectUserAuthKey(ctx, conn, user, pubPemStr)
	if nfo != nil && err == nil {
		s.log.Debugf("db %q public key authorized: %s", user, nfo.Comment)
		return true, nil
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// user's public key not found in database
			return false, nil
		}
		s.log.Warnf("db %q public key, %s", user, err.Error())
		return false, err
	}
	return false, nil
}

// it returns (isValid, reason, token)
func (s *Server) ValidateUserPassword(ctx context.Context, user string, password string) (bool, string, error) {
	// if password is otp that issued by ssh server
	if strings.HasPrefix(password, "$otp$") {
		otp := strings.TrimPrefix(password, "$otp$")
		if spi.VerifyToken(otp, 0) {
			return true, "one-time password authorized", nil
		}
	}
	// otherwise, check password with database
	dsn := spi.DefaultDSN(map[string]string{"user": user, "password": password}, "auth_key_pem", "auth_key_file")
	db, err := sql.Open("machbase", dsn)
	if err != nil {
		return false, err.Error(), nil
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err.Error(), nil
	}
	conn.Close()
	return true, "password authorized", nil
}

func (s *Server) runSqlScriptFile(title string, path string) error {
	if path == "" {
		return nil
	}
	if stat, err := os.Stat(path); err != nil {
		s.log.Warnf("fail to read script %s, %q", err.Error(), path)
		return nil
	} else if stat.IsDir() {
		s.log.Warnf("fail to read script dir %q", path)
		return nil
	}
	fd, err := os.Open(path)
	if err != nil {
		s.log.Warnf("fail to load script %s, %q", err.Error(), path)
		return nil
	}
	defer fd.Close()

	if lines, err := loadSqlScriptFile(fd); err != nil {
		s.log.Warnf("fail to load script file %s, %q", err.Error(), path)
		return nil
	} else {
		if err := s.runSqlScripts(title, lines); err != nil {
			return fmt.Errorf("fail to run script %s, %q", err.Error(), path)
		}
	}
	return nil
}

func (s *Server) runSqlScripts(title string, queries []string) error {
	if len(queries) == 0 {
		return nil
	}
	if len(queries) == 1 && queries[0] == "" {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := spi.Connect(ctx, "sys")
	if err != nil {
		s.log.Error("ERR", err.Error())
		return err
	}
	for n, sqlText := range queries {
		result, err := conn.ExecContext(ctx, sqlText)
		_ = result
		if err != nil {
			s.log.Warnf("%s[%d] %s %s", title, n, err.Error(), sqlText)
			break
		} else {
			s.log.Debugf("%s[%d] %s", title, n, sqlText)
		}
	}
	conn.Close()
	return nil
}

func loadSqlScriptFile(in io.Reader) ([]string, error) {
	reader := bufio.NewReader(in)
	lineno := 0
	ret := []string{}

	buff := []byte{}
	lineBuff := []string{}
	for {
		lineno++
		part, isPrefix, err := reader.ReadLine()
		if err != nil {
			if err != io.EOF {
				return ret, fmt.Errorf("line %d %s", lineno, err.Error())
			}
			break
		}
		buff = append(buff, part...)
		if isPrefix {
			continue
		}
		subLine := string(buff)
		buff = buff[:0]

		if strings.HasPrefix(subLine, "#") || strings.HasPrefix(subLine, "--") {
			continue
		}
		subLine = strings.TrimSpace(subLine)
		if len(subLine) == 0 {
			// skip empty line
			continue
		}

		lineBuff = append(lineBuff, subLine)
		if !strings.HasSuffix(subLine, ";") {
			continue
		}

		line := strings.Join(lineBuff, " ")
		line = strings.TrimSuffix(line, ";")
		lineBuff = lineBuff[:0]

		ret = append(ret, line)
	}
	return ret, nil
}

// write virtual files on shared dir, for example, for cli configuration
func (s *Server) writeSharedInfo(filename string, data any) error {
	if s.serviceController == nil {
		return fmt.Errorf("service controller is not initialized")
	}
	filename = "/" + strings.TrimPrefix(filename, "/")
	var err error
	switch val := data.(type) {
	case string:
		err = s.serviceController.WriteSharedFileString(filename, val)
	default:
		err = s.serviceController.WriteSharedFileJSON(filename, val)
	}
	return err
}

func (s *Server) initShellProvider() error {
	tcpCandidates := []string{}
	for _, addr := range s.Http.Listeners {
		if !strings.HasPrefix(addr, "tcp://") {
			continue
		}
		tcpCandidates = append(tcpCandidates, strings.TrimPrefix(addr, "tcp://"))
	}
	if len(tcpCandidates) == 0 {
		s.log.Warn("no port found for internal communication")
		return nil
	}

	candidate := ""
	for _, addr := range tcpCandidates {
		if isLoopbackCandidate(addr) {
			candidate = addr
			break
		}
	}
	if candidate == "" {
		for _, addr := range tcpCandidates {
			if !isAnyIfaceCandidate(addr) {
				continue
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				continue
			}
			// Use IPv6 loopback for IPv6 any address, IPv4 loopback for IPv4 any address
			loopbackIP := "127.0.0.1"
			if strings.Contains(host, ":") {
				loopbackIP = "::1"
			}
			candidate = net.JoinHostPort(loopbackIP, port)
			break
		}
	}
	if candidate == "" {
		candidate = tcpCandidates[0]
	}

	shellCmd := []string{}
	if len(os.Args) > 0 {
		// The "[[shell]]" is placeholder for "shell" and "jsh"
		if executable, err := os.Executable(); err != nil {
			shellCmd = append(shellCmd, quoteCommandArg(os.Args[0]), "[[shell]]")
		} else {
			shellCmd = append(shellCmd, quoteCommandArg(executable), "[[shell]]")
		}
	}
	fsMgr := s.fileService
	for _, tab := range fsMgr.ProcessWorkFSTabs() {
		shellCmd = append(shellCmd, "-v", quoteCommandArg(tab.MountPoint+"="+tab.Source))
	}
	cmdLine := strings.Join(shellCmd, " ")
	// neo-shell require -server option
	defaultShellCmd := strings.Replace(cmdLine, "[[shell]]", "shell", 1) + " -server " + candidate
	s.models.SetDefaultShellCommand(defaultShellCmd)
	s.log.Trace("Set shell command:", defaultShellCmd)
	// jsh
	defaultJshCmd := strings.Replace(cmdLine, "[[shell]]", "jsh", 1)
	s.log.Trace("Set jsh command:", defaultJshCmd)
	s.models.SetDefaultJshCommand(defaultJshCmd)
	return nil
}

// quoteCommandArg wraps arg in double quotes for the user-visible shell command.
// The value is kept verbatim, unlike %q, so Windows paths keep single
// backslashes; util.SplitFields only strips the surrounding quotes.
func quoteCommandArg(arg string) string {
	return `"` + arg + `"`
}

func isLoopbackCandidate(candidate string) bool {
	host := candidate
	if parsedHost, _, err := net.SplitHostPort(candidate); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

// isAnyIfaceCandidate checks if the candidate address is bound to any interface (
func isAnyIfaceCandidate(candidate string) bool {
	host := candidate
	if parsedHost, _, err := net.SplitHostPort(candidate); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsUnspecified()
}

// sshd shell provider
func (s *Server) provideShellForSsh(user string, shellId string) *SshShell {
	shellId = strings.ToUpper(shellId)
	shellDef, _ := s.models.GetShell(context.Background(), model.UserScope{User: user}, shellId)
	if shellDef == nil {
		return nil
	}

	parsed := util.SplitFields(shellDef.Command, true)
	if len(parsed) == 0 {
		return nil
	}

	shell := &SshShell{}

	shell.Cmd = parsed[0]
	if len(parsed) > 1 {
		shell.Args = parsed[1:]
	}

	shell.Envs = append([]string{}, os.Environ()...)
	if runtime.GOOS == "windows" {
		has := false
		for _, env := range shell.Envs {
			if strings.HasPrefix(env, "USERPROFILE=") {
				has = true
				break
			}
		}
		if !has {
			userHomeDir, err := os.UserHomeDir()
			if err != nil {
				userHomeDir = "."
			}
			shell.Envs = append(shell.Envs, "USERPROFILE="+userHomeDir)
		}
	}
	return shell
}

func (s *Server) cleanupServiceProxies(serviceName string) {
	if s == nil || s.proxyMgr == nil || serviceName == "" {
		return
	}
	removed, err := s.proxyMgr.Unregister(ProxyUnregisterRequest{Service: serviceName})
	if err != nil {
		if s.log != nil {
			s.log.Warnf("service %s proxy cleanup failed: %v", serviceName, err)
		}
		return
	}
	if len(removed) > 0 && s.log != nil {
		s.log.Infof("service %s proxy cleanup removed %d entries", serviceName, len(removed))
	}
}

// registerProxy registers a service proxy entry.
//
// params:
//   - req: proxy registration request
//
// return: registered proxy snapshot
func (s *Server) registerProxy(req ProxyRegisterRequest) (ProxyEntrySnapshot, error) {
	if s.proxyMgr == nil {
		s.proxyMgr = NewProxyManager()
	}
	return s.proxyMgr.Register(req)
}

// unregisterProxy removes service proxy entries by filter.
//
// params:
//   - req: proxy unregister request
//
// return: removed proxy snapshots
func (s *Server) unregisterProxy(req ProxyUnregisterRequest) ([]ProxyEntrySnapshot, error) {
	if s.proxyMgr == nil {
		s.proxyMgr = NewProxyManager()
	}
	return s.proxyMgr.Unregister(req)
}

// listProxies lists service proxy entries.
//
// params:
//   - service: service name filter
//
// return: proxy snapshot list
func (s *Server) listProxies(service string) ([]ProxyEntrySnapshot, error) {
	if s.proxyMgr == nil {
		return []ProxyEntrySnapshot{}, nil
	}
	return s.proxyMgr.List(service), nil
}

// getProxy gets one service proxy entry.
//
// params:
//   - req: proxy lookup request
//
// return: proxy snapshot
func (s *Server) getProxy(req ProxyGetRequest) (ProxyEntrySnapshot, error) {
	if s.proxyMgr == nil {
		return ProxyEntrySnapshot{}, errProxyNotFound
	}
	return s.proxyMgr.Get(req)
}
