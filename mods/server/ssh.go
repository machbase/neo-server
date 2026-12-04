package server

import (
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/machbase/neo-server/v8/jsh/service"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/mods/model"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

type SshOption func(s *sshd)

// Factory
func NewSsh(options ...SshOption) (*sshd, error) {
	s := &sshd{
		log:            logging.GetLog("sshd"),
		forwardHandler: &ssh.ForwardedTCPHandler{},
	}
	for _, opt := range options {
		opt(s)
	}
	return s, nil
}

// ListenAddresses
func WithSshListenAddress(addrs ...string) SshOption {
	return func(s *sshd) {
		s.listenAddresses = append(s.listenAddresses, addrs...)
	}
}

// ServerKeyPath
func WithSshServerKeyPath(path string) SshOption {
	return func(s *sshd) {
		s.serverKeyPath = path
	}
}

// IdleTimeout
func WithSshIdleTimeout(timeout time.Duration) SshOption {
	return func(s *sshd) {
		s.idleTimeout = timeout
	}
}

// AuthServer
func WithSshAuthServer(authSvc *Server) SshOption {
	return func(s *sshd) {
		s.authServer = authSvc
	}
}

// MotdMessage
func WithSshMotdMessage(msg string) SshOption {
	return func(s *sshd) {
		s.motdMessage = msg
	}
}

type sshd struct {
	log   logging.Log
	alive bool

	dumpInput  bool
	dumpOutput bool

	listenAddresses []string
	idleTimeout     time.Duration
	serverKeyPath   string
	motdMessage     string
	authServer      *Server

	sshServer *ssh.Server
	listeners []net.Listener

	forwardHandler *ssh.ForwardedTCPHandler
	childrenLock   sync.Mutex
	children       map[int]*os.Process
}

func (svr *sshd) Start() error {
	svr.alive = true

	signers := []ssh.Signer{}
	if signer, err := signerFromPath(svr.serverKeyPath, ""); err != nil {
		return err
	} else if signer != nil {
		signers = append(signers, signer)
	}

	svr.sshServer = &ssh.Server{
		IdleTimeout: svr.idleTimeout,
		HostSigners: signers,
	}
	svr.sshServer.Handler = svr.defaultHandler
	svr.sshServer.PasswordHandler = svr.passwordHandler
	svr.sshServer.PublicKeyHandler = svr.publicKeyHandler
	svr.sshServer.SubsystemHandlers = map[string]ssh.SubsystemHandler{
		"sftp": svr.SftpHandler,
	}
	svr.sshServer.LocalPortForwardingCallback = func(ctx ssh.Context, destinationHost string, destinationPort uint32) bool {
		if ctx.User() != "sys" {
			return false
		}
		svr.log.Debugf("port forwarding %s, dest-> %s:%d", ctx.RemoteAddr(), destinationHost, destinationPort)
		return true
	}
	svr.sshServer.ReversePortForwardingCallback = func(ctx ssh.Context, bindHost string, bindPort uint32) bool {
		if ctx.User() != "sys" {
			return false
		}
		svr.log.Debugf("reverse port forwarding bindHost:%s bindPort:%d", bindHost, bindPort)
		return true
	}
	svr.sshServer.ChannelHandlers = map[string]ssh.ChannelHandler{
		"direct-tcpip": ssh.DirectTCPIPHandler,
		"session":      ssh.DefaultSessionHandler,
		"default": func(srv *ssh.Server, conn *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
			svr.log.Debugf("unknown channel type %s", newChan.ChannelType())
			newChan.Reject(gossh.UnknownChannelType, "unknown channel type")
		},
	}
	svr.sshServer.RequestHandlers = map[string]ssh.RequestHandler{
		"tcpip-forward":        svr.forwardHandler.HandleSSHRequest,
		"cancel-tcpip-forward": svr.forwardHandler.HandleSSHRequest,
		"keepalive@openssh.com": func(ctx ssh.Context, srv *ssh.Server, req *gossh.Request) (ok bool, payload []byte) {
			svr.log.Trace("keepalive@openssh.com")
			return true, nil
		},
		"default": func(ctx ssh.Context, srv *ssh.Server, req *gossh.Request) (bool, []byte) {
			svr.log.Debugf("unknown request type %s", req.Type)
			return false, nil
		},
	}

	for _, listen := range svr.listenAddresses {
		listenAddress := strings.TrimPrefix(listen, "tcp://")

		ln, err := net.Listen("tcp", listenAddress)
		if err != nil {
			return fmt.Errorf("machshell, %s", err.Error())
		}
		svr.listeners = append(svr.listeners, ln)

		go func() {
			err := svr.sshServer.Serve(ln)
			if err != nil {
				if svr.alive && !errors.Is(err, ssh.ErrServerClosed) {
					svr.log.Warnf("machshell-listen %s", err.Error())
				}
			}
		}()
		svr.log.Infof("SSHD Listen %s", listen)
	}
	return nil
}

func (svr *sshd) Stop() {
	svr.childrenLock.Lock()
	defer svr.childrenLock.Unlock()
	svr.alive = false

	for svr.sshServer != nil {
		svr.sshServer.Close()
		svr.sshServer = nil
	}

	for _, l := range svr.listeners {
		l.Close()
	}

	for _, child := range svr.children {
		err := child.Kill()
		if err != nil {
			svr.log.Infof("kill remaining shell %d %s", child.Pid, err.Error())
		} else {
			svr.log.Infof("kill remaining shell %d", child.Pid)
		}
	}
}

func (svr *sshd) defaultHandler(ss ssh.Session) {
	svr.log.Debug("session open", ss.RemoteAddr())
	if len(ss.Command()) > 0 {
		svr.commandHandler(ss)
	} else {
		svr.shellHandler(ss)
	}
	svr.log.Debug("session close", ss.RemoteAddr())
}

func (svr *sshd) addChild(child *os.Process) {
	svr.childrenLock.Lock()
	defer svr.childrenLock.Unlock()
	if !svr.alive {
		return
	}
	if svr.children == nil {
		svr.children = make(map[int]*os.Process)
	}
	svr.children[child.Pid] = child
}

func (svr *sshd) removeChild(child *os.Process) {
	svr.childrenLock.Lock()
	defer svr.childrenLock.Unlock()
	if !svr.alive {
		return
	}
	delete(svr.children, child.Pid)
}

func (svr *sshd) shell(user string, shellId string) *SshShell {
	if svr.authServer == nil {
		return nil
	}
	return svr.authServer.provideShellForSsh(user, shellId)
}

const (
	sshContextPasswordKey = "ssh-password"
	sshContextUserKey     = "ssh-user"
	sshTokenOnlyUser      = "neo-mcp"
)

func (svr *sshd) passwordHandler(ctx ssh.Context, password string) bool {
	if svr.authServer == nil {
		return false
	}
	user := ctx.User()
	if strings.Contains(user, ":") {
		user = strings.Split(user, ":")[0]
	}
	user = strings.ToLower(user)
	username, proxied := spi.ParseUserName(user)
	if proxied {
		user = username.Login
	}

	if _, _, looksLikeToken := ParseApiToken(password); looksLikeToken {
		tokenUser, valid, err := svr.authServer.ValidateClientToken(ctx, password)
		if err != nil {
			svr.log.Errorf("token auth", err.Error())
			return false
		}
		if !valid || tokenUser == "" {
			return false
		}
		if !strings.EqualFold(user, sshTokenOnlyUser) && !strings.EqualFold(user, tokenUser) {
			svr.log.Warnf("token user mismatch for SSH user %s", user)
			return false
		}
		otp := spi.IssueToken()
		if otp == "" {
			svr.log.Warnf("issue token failed for user %s", tokenUser)
			return false
		}
		ctx.SetValue(sshContextUserKey, tokenUser)
		ctx.SetValue(sshContextPasswordKey, "$otp$"+otp)
		return true
	}

	if valid, _, err := svr.authServer.ValidateUserPassword(ctx, user, password); err != nil {
		svr.log.Errorf("user auth", err.Error())
		return false
	} else if !valid {
		return false
	}
	ctx.SetValue(sshContextUserKey, user)
	if proxied {
		token := spi.IssueToken()
		if token == "" {
			svr.log.Warnf("issue token failed for user %s", user)
			return false
		}
		password = "$otp$" + token
	}
	// pass the password to the ssh session context for later use in shell environment variable.
	// it is needed for the neo-shell/jsh to work with database connection.
	ctx.SetValue(sshContextPasswordKey, password)
	return true
}

func (svr *sshd) publicKeyHandler(ctx ssh.Context, key ssh.PublicKey) bool {
	if svr.authServer == nil {
		return false
	}
	user := ctx.User()
	if strings.Contains(user, ":") {
		user = strings.Split(user, ":")[0]
	}
	user = strings.ToLower(user)
	if username, proxied := spi.ParseUserName(user); proxied {
		user = username.Login
	}

	if valid, err := svr.authServer.ValidateUserPublicKey(ctx, user, key); err != nil {
		svr.log.Error("ERR", err.Error())
		return false
	} else if !valid {
		return false
	}
	ctx.SetValue(sshContextUserKey, user)

	// If public key auth is successful,
	token := spi.IssueToken()
	if token == "" {
		svr.log.Warnf("issue token failed for user %s", user)
		return false
	}
	// pass the token to the ssh session context for later use in shell environment variable.
	// it is needed for the neo-shell/jsh to work with database connection.
	ctx.SetValue(sshContextPasswordKey, "$otp$"+token)
	return true
}

type SshShell struct {
	Cmd  string
	Args []string
	Envs []string
}

func (svr *sshd) motdProvider(user string) string {
	return fmt.Sprintf("Greetings, %s\r\n%s\r\n",
		strings.ToUpper(user), svr.motdMessage)
}

// splitUserAndShell splits USER and SHELL_ID and CMD from the user string.
func (svr *sshd) splitUserAndShell(user string) UsernameComposite {
	ret := UsernameComposite{}

	if strings.HasPrefix(strings.ToLower(user), "sys+") {
		// only sys user can use this feature
		toks := strings.SplitN(user, "+", 2)
		ret.user = toks[0]
		ret.command = toks[1]
	} else if strings.Contains(user, ":") {
		toks := strings.SplitN(user, ":", 2)
		ret.user = toks[0]
		ret.shellId = toks[1]
		if strings.Contains(ret.shellId, "@") {
			toks = strings.SplitN(ret.shellId, "@", 2)
			ret.shellId = toks[0]
			ret.consoleId = toks[1]
		}
	} else {
		ret.user = user
		ret.shellId = model.SHELLID_SHELL
	}
	return ret
}

type UsernameComposite struct {
	user      string
	shellId   string
	consoleId string
	command   string
}

func (svr *sshd) findShell(ss ssh.Session) (string, *SshShell, string) {
	var shell *SshShell
	var shellId string
	var command string

	user := ss.User()
	username, proxied := spi.ParseUserName(user)
	if proxied {
		user = username.Proxy
	}
	uc := svr.splitUserAndShell(user)
	if authenticatedUser, ok := ss.Context().Value(sshContextUserKey).(string); ok && authenticatedUser != "" {
		if !proxied || !strings.EqualFold(username.Login, authenticatedUser) {
			uc.user = authenticatedUser
		}
	}
	user, shellId, command = uc.user, uc.shellId, uc.command
	if command != "" {
		shell = &SshShell{
			Cmd:  command,
			Envs: make([]string, 0),
		}
		return user, shell, ""
	}

	shell = svr.shell(user, shellId)
	if shell == nil {
		return user, nil, shellId
	}

	return user, shell, shellId
}

func (svr *sshd) SftpHandler(sess ssh.Session) {
	debugStream := io.Discard
	workDir := svr.authServer.fileRootDir()
	if workDir == "" {
		svr.log.Warn("sftp request rejected: no --file root is configured")
		return
	}
	serverOptions := []sftp.ServerOption{
		sftp.WithDebug(debugStream),
		sftp.WithServerWorkingDirectory(workDir),
	}
	server, err := sftp.NewServer(
		sess,
		serverOptions...,
	)
	if err != nil {
		svr.log.Warn("sftp server init error:", err)
		return
	}
	svr.log.Debug("sftp client start session")
	if err := server.Serve(); err == io.EOF {
		// FIXME: sess doesn't return io.EOF when client disconnects
		server.Close()
		svr.log.Debug("sftp client exited session")
	} else if err != nil {
		svr.log.Warn("sftp server completed with error:", err)
	}
}

func (svr *sshd) findAndConfigureShell(ss ssh.Session) (string, *SshShell, func()) {
	user, shell, shellId := svr.findShell(ss)
	svr.log.Debugf("shell open %s from %s", user, ss.RemoteAddr())

	if shell == nil {
		return user, nil, func() {}
	}

	if shellId != model.SHELLID_SHELL && shellId != model.SHELLID_JSH {
		return user, shell, func() {}
	}

	secretPassword := ""
	pass := ss.Context().Value(sshContextPasswordKey)
	if password, ok := pass.(string); ok && password != "" {
		secretPassword = password
	}
	secretEnv := []string{"NEOSHELL_USER", user}
	if secretPassword != "" {
		secretEnv = append(secretEnv, "NEOSHELL_PASSWORD", secretPassword)
	}
	if strings.HasPrefix(secretPassword, "$otp$") {
		secretEnv = append(secretEnv, "NEOSHELL_IDENTITY_FILE", "@"+svr.serverKeyPath, "NEOSHELL_SERVER_IDENTITY", "true")
	}
	cleanupSecret := svr.appendNeoShellSecretEnv(shell, secretEnv...)

	if svr.authServer.serviceController != nil {
		shell.Args = append(shell.Args, "-e", fmt.Sprintf("SERVICE_CONTROLLER=%s",
			svr.authServer.serviceController.Address()))
	}
	return user, shell, cleanupSecret
}

func (svr *sshd) commandHandler(ss ssh.Session) {
	user, shell, shellId := svr.findShell(ss)
	svr.log.Debugf("shell open %s from %s", user, ss.RemoteAddr())

	if shell == nil {
		io.WriteString(ss, "No shell found\n")
		ss.Exit(1)
		return
	}

	if shellId == model.SHELLID_SHELL {
		// If public key auth is successful,
		token := spi.IssueToken()
		if token == "" {
			svr.log.Warnf("issue token failed for user %s", user)
			return
		}

		secretEnv := []string{
			"NEOSHELL_USER", user,
			"NEOSHELL_PASSWORD", "$otp$" + token,
			"NEOSHELL_IDENTITY_FILE", "@" + svr.serverKeyPath,
			"NEOSHELL_SERVER_IDENTITY", "true",
		}
		cleanupSecret := svr.appendNeoShellSecretEnv(shell, secretEnv...)
		defer cleanupSecret()
		if svr.authServer.serviceController != nil {
			shell.Args = append(shell.Args, "-e", fmt.Sprintf("SERVICE_CONTROLLER=%s",
				svr.authServer.serviceController.Address()))
		}
	}

	cmdArr := []string{shell.Cmd}
	cmdArr = append(cmdArr, shell.Args...)
	cmdArr = append(cmdArr, ss.Command()...)
	if len(cmdArr) == 0 {
		io.WriteString(ss, "Invalid Command\n")
		ss.Exit(1)
		return
	}

	// []string{"scp", "-t", "/data/logs/a.txt"}
	svr.log.Tracef("%s command %+v", ss.User(), cmdArr)
	cmd := exec.Command(cmdArr[0], cmdArr[1:]...)
	cmd.Env = append(cmd.Env, shell.Envs...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		svr.log.Warnf("%s could not open stdin pipe %s", ss.User(), err.Error())
		io.WriteString(ss, "Can not open stdin pipe\n")
		ss.Exit(1)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		svr.log.Warnf("%s could not open stdout pipe %s", ss.User(), err.Error())
		io.WriteString(ss, "Can not open stdout pipe\n")
		ss.Exit(1)
		return
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		svr.log.Warnf("%s could not open stderr pipe %s", ss.User(), err.Error())
		io.WriteString(ss, "Can not open stderr pipe\n")
		ss.Exit(1)
		return
	}

	breakChan := make(chan bool)
	sigChan := make(chan ssh.Signal)
	cmdChan := make(chan int, 1)

	ss.Break(breakChan)
	ss.Signals(sigChan)

	var outputWG sync.WaitGroup
	outputWG.Add(2)

	go func() {
		_, err := io.Copy(stdin, ss)
		if err != nil {
			svr.log.Warnf("%s stdin  err %s", ss.User(), err.Error())
		}
		svr.log.Tracef("%s stdin  close", ss.User())
		stdin.Close()
	}()
	go func() {
		_, err := io.Copy(ss, stdout)
		if err != nil && !errors.Is(err, io.EOF) {
			svr.log.Warnf("%s stdout err %s", ss.User(), err.Error())
		}
		svr.log.Tracef("%s stdout close", ss.User())
		stdout.Close()
		outputWG.Done()
	}()
	go func() {
		_, err := io.Copy(ss, stderr)
		if err != nil {
			svr.log.Warnf("%s stderr err %s", ss.User(), err.Error())
		}
		svr.log.Tracef("%s stderr close", ss.User())
		stderr.Close()
		outputWG.Done()
	}()
	go func() {
		exitCode := 1
		err = cmd.Run()
		if err != nil {
			svr.log.Infof("%s command fail %s", ss.User(), err.Error())
		} else if cmd.ProcessState == nil {
			svr.log.Warnf("%s command state error:%s", ss.User(), cmd.Err)
		} else {
			exitCode = cmd.ProcessState.ExitCode()
		}
		ss.Exit(exitCode)

		cmdChan <- exitCode
		svr.log.Tracef("%s exit %d", ss.User(), exitCode)
	}()

eventLoop:
	for {
		svr.log.Tracef("%s wait command to finish", ss.User())
		select {
		case sig := <-sigChan:
			svr.log.Tracef("%s signal %d", ss.User(), sig)
			break eventLoop
		case flag := <-breakChan:
			svr.log.Tracef("%s break %t", ss.User(), flag)
			break eventLoop
		case <-cmdChan:
			break eventLoop
		}
	}
	svr.log.Tracef("%s done", ss.User())
	outputWG.Wait()
	ss.Close()
}

func NewIODebugger(log logging.Log, prefix string) io.Writer {
	return &inoutWriter{
		prefix: prefix,
		log:    log,
	}
}

type inoutWriter struct {
	prefix string
	log    logging.Log
}

func (iow *inoutWriter) Write(b []byte) (int, error) {
	iow.log.Infof("%s %s", iow.prefix, strings.TrimSpace(hex.Dump(b)))
	return len(b), nil
}

func signerFromPath(keypath, password string) (ssh.Signer, error) {
	var signer ssh.Signer
	if len(keypath) > 0 {
		pemBytes, err := os.ReadFile(keypath)
		if err != nil {
			return signer, fmt.Errorf("server key, %s", err.Error())
		}
		var keypass []byte
		if len(password) > 0 {
			keypass = []byte(password)
		}
		signer, err = signerFromPem(pemBytes, keypass)
		if err != nil {
			return signer, fmt.Errorf("server signer, %s", err.Error())
		}
	}
	return signer, nil
}

func signerFromPem(pemBytes []byte, password []byte) (ssh.Signer, error) {
	// read pem block
	err := errors.New("pem decode failed, no key found")
	pemBlock, _ := pem.Decode(pemBytes)
	if pemBlock == nil {
		return nil, err
	}

	if password != nil {
		// decrypt PEM
		// TODO legacy PEM RFC1423 is insecure
		pemBlock.Bytes, err = x509.DecryptPEMBlock(pemBlock, []byte(password))
		if err != nil {
			return nil, fmt.Errorf("decrypting PEM block failed %v", err)
		}
	}

	// get RSA, EC or DSA key
	key, err := parsePemBlock(pemBlock)
	if err != nil {
		return nil, err
	}

	// generate signer instance from key
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		return nil, fmt.Errorf("creating signer from encrypted key failed %v", err)
	}

	return signer, nil
}

func parsePemBlock(block *pem.Block) (interface{}, error) {
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing PKCS private key failed %v", err)
		} else {
			return key, nil
		}
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing EC private key failed %v", err)
		} else {
			return key, nil
		}
	case "DSA PRIVATE KEY":
		key, err := gossh.ParseDSAPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing DSA private key failed %v", err)
		} else {
			return key, nil
		}
	default:
		return nil, fmt.Errorf("parsing private key failed, unsupported key type %q", block.Type)
	}
}

func (svr *sshd) appendNeoShellSecretEnv(shell *SshShell, keyValues ...string) func() {
	if shell == nil {
		return func() {}
	}
	items := make([]service.SecretItem, 0, len(keyValues)/2)
	filterNames := []string{service.SecretRefEnv}
	for i := 0; i+1 < len(keyValues); i += 2 {
		key := keyValues[i]
		if key == "" {
			continue
		}
		items = append(items, service.SecretItem{Key: key, Value: keyValues[i+1]})
		filterNames = append(filterNames, key)
	}
	shell.Envs = filterSecretEnv(shell.Envs, filterNames...)
	if len(items) == 0 {
		return func() {}
	}
	if svr.authServer != nil && svr.authServer.serviceController != nil {
		token, err := svr.authServer.serviceController.PutSecret(items, 30*time.Second)
		if err == nil {
			shell.Envs = append(shell.Envs, fmt.Sprintf("%s=%s", service.SecretRefEnv, token))
			return func() {
				svr.authServer.serviceController.RevokeSecret(token)
			}
		}
		if svr.log != nil {
			svr.log.Warnf("neo shell secret broker unavailable: %s", err.Error())
		}
	}

	for _, item := range items {
		shell.Envs = append(shell.Envs, fmt.Sprintf("%s=%s", item.Key, item.Value))
	}
	return func() {}
}

func filterSecretEnv(envs []string, names ...string) []string {
	filtered := envs[:0]
	for _, env := range envs {
		if hasAnyEnvName(env, names...) {
			continue
		}
		filtered = append(filtered, env)
	}
	return filtered
}

func hasAnyEnvName(env string, names ...string) bool {
	for _, name := range names {
		if hasEnvName(env, name) {
			return true
		}
	}
	return false
}

func hasEnvName(env string, name string) bool {
	return len(env) > len(name) && env[:len(name)] == name && env[len(name)] == '='
}
