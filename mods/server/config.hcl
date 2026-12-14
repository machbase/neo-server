
define DEF {
    LISTEN_HOST       = flag("--host", "127.0.0.1")
    SHELL_PORT        = flag("--shell-port", "5652")
    MQTT_PORT         = flag("--mqtt-port", "5653")
    MQTT_SOCK         = flag("--mqtt-sock", "${tempDir()}/machbase-neo-mqtt-${flag("--mqtt-port", 5653)}.sock")
    HTTP_PORT         = flag("--http-port", "5654")
    HTTP_SOCK         = flag("--http-sock", "${tempDir()}/machbase-neo-http-${flag("--http-port", 5654)}.sock")
    MACH_PORT         = flag("--mach-port", "5656")
    PG_WIRE_PORT      = flag("--pg-wire-port", "5655") // -1 disables the PostgreSQL wire listener
}

define VARS {
    PREF_DIR          = flag("--pref", prefDir("machbase"))
    DATA_DIR          = flag("--data", "${execDir()}/machbase_home")
    FILE_DIR          = flag("--file", "${execDir()}")
    BACKUP_DIR        = flag("--backup-dir", "${execDir()}/backups")
    UI_DIR            = flag("--ui", "")
    MACH_LISTEN_HOST  = flag("--mach-listen-host", DEF_LISTEN_HOST)
    MACH_LISTEN_PORT  = flag("--mach-listen-port", DEF_MACH_PORT)
    SHELL_LISTEN_HOST = flag("--shell-listen-host", DEF_LISTEN_HOST)
    SHELL_LISTEN_PORT = flag("--shell-listen-port", DEF_SHELL_PORT)
    HTTP_LISTEN_HOST  = flag("--http-listen-host", DEF_LISTEN_HOST)
    HTTP_LISTEN_PORT  = flag("--http-listen-port", DEF_HTTP_PORT)
    HTTP_LISTEN_SOCK  = flag("--http-listen-sock", DEF_HTTP_SOCK)
    MQTT_LISTEN_HOST  = flag("--mqtt-listen-host", DEF_LISTEN_HOST)
    MQTT_LISTEN_PORT  = flag("--mqtt-listen-port", DEF_MQTT_PORT)
    MQTT_LISTEN_SOCK  = flag("--mqtt-listen-sock", DEF_MQTT_SOCK)
    PG_WIRE_LISTEN_HOST = flag("--pg-wire-listen-host", DEF_LISTEN_HOST)
    PG_WIRE_LISTEN_PORT = flag("--pg-wire-listen-port", DEF_PG_WIRE_PORT)
    PG_WIRE_ALLOW_LEGACY_CANCEL = flag("--pg-wire-allow-legacy-cancel", false)
    PG_WIRE_MAX_CONNS   = flag("--pg-wire-max-conns", 100)
    PG_WIRE_IDLE_TIMEOUT       = flag("--pg-wire-idle-timeout", "0")       // 0 disables
    PG_WIRE_IDLE_IN_TX_TIMEOUT = flag("--pg-wire-idle-in-tx-timeout", "0") // 0 disables
    PG_WIRE_WRITE_TIMEOUT      = flag("--pg-wire-write-timeout", "5m")     // 0 disables
    MQTT_MAXMESSAGE   = flag("--mqtt-max-message", 1048576) // 1MB
    MQTT_PERSISTENCE  = flag("--mqtt-persistence", false)

    HTTP_ENABLE_TOKENAUTH = flag("--http-enable-token-auth", true)
    MQTT_ENABLE_TOKENAUTH = flag("--mqtt-enable-token-auth", true)
    MQTT_ENABLE_TLS       = flag("--mqtt-enable-tls", false)

    HTTP_DEBUG_MODE       = flag("--http-debug", false)
    HTTP_DEBUG_LATENCY    = flag("--http-debug-latency", "0")
    HTTP_READBUF_SIZE     = flag("--http-readbuf-size", 0)  // 0 means default, bytes
    HTTP_WRITEBUF_SIZE    = flag("--http-writebuf-size", 0) // 0 means default, bytes
    HTTP_LINGER           = flag("--http-linger", -1)       // -1 means disable so_linger, >= 0 means set so_linger
    HTTP_KEEPALIVE        = flag("--http-keepalive", 0)     // 0 means disable, > 0 means enable and set_keepalive_period in seconds
    HTTP_READ_HEADER_TIMEOUT = flag("--http-read-header-timeout", "10s")
    HTTP_IDLE_TIMEOUT        = flag("--http-idle-timeout", "2m")
    HTTP_ALLOW_STATZ      = flag("--http-allow-statz", "")  // allow statz for the given IP address
    HTTP_STATZ_TOKEN      = flag("--http-statz-token", "")  // Bearer token for statz
    HTTP_QUERY_CYPHER     = flag("--http-query-cypher", "") // format: "alg=AES key=1234567890abcdef pad=pkcs5"

    MAX_OPEN_CONN         = flag("--max-open-conn", -1)
    MAX_IDLE_CONN         = flag("--max-idle-conn", 2)
    CONN_MAX_LIFETIME     = flag("--conn-max-lifetime", "10m")
    CONN_MAX_IDLETIME     = flag("--conn-max-idletime", "1m")

    MAX_POOL_SIZE         = flag("--max-pool-size", 0)           // deprecated
    MAX_OPEN_CONN_FACTOR  = flag("--max-open-conn-factor", 2.0)  // deprecated
    MAX_OPEN_QUERY        = flag("--max-open-query", 0)          // deprecated
    MAX_OPEN_QUERY_FACTOR = flag("--max-open-query-factor", 2.0) // deprecated

    EXPERIMENT_MODE       = flag("--experiment", false)
    MACHBASE_INIT_OPTION  = flag("--machbase-init-option", 2)
    CREATEDB_SCRIPT_FILES = flag("--createdb-script-files", "")
    STATZ_OUT             = flag("--statz-out", "")
}

module "machbase.com/neo-logging" {
    name = "neolog"
    config {
        Console                     = false
        Filename                    = flag("--log-filename", "-")
        Append                      = flag("--log-append", true)
        RotateSchedule              = flag("--log-rotate-schedule", "@midnight")
        MaxSize                     = flag("--log-max-size", 10)
        MaxBackups                  = flag("--log-max-backups", 1)
        MaxAge                      = flag("--log-max-age", 7)
        Compress                    = flag("--log-compress", false)
        UTC                         = flag("--log-time-utc", false)
        DefaultPrefixWidth          = 16
        DefaultEnableSourceLocation = flag("--log-source-location", false)
        DefaultLevel                = flag("--log-level", "INFO")
        Levels = [
            { Pattern="neo*", Level="TRACE" },
            { Pattern="http-log", Level="DEBUG" },
        ]
    }
}

module "machbase.com/neo-server" {
    name = "neosvr"
    config {
        PrefDir          = VARS_PREF_DIR
        DataDir          = VARS_DATA_DIR
        FileDirs         = [ "/=${VARS_FILE_DIR}" ]
        BackupDir        = VARS_BACKUP_DIR
        ExperimentMode   = VARS_EXPERIMENT_MODE
        MachbaseInitOption  = VARS_MACHBASE_INIT_OPTION
        StatzOut            = VARS_STATZ_OUT
        CreateDBScriptFiles = [ VARS_CREATEDB_SCRIPT_FILES ]
        MaxPoolSize          = VARS_MAX_POOL_SIZE
        MaxOpenConn          = VARS_MAX_OPEN_CONN
        MaxIdleConn          = VARS_MAX_IDLE_CONN
        ConnMaxLifetime      = VARS_CONN_MAX_LIFETIME
        ConnMaxIdleTime      = VARS_CONN_MAX_IDLETIME
        MaxOpenConnFactor    = VARS_MAX_OPEN_CONN_FACTOR
        MaxOpenQuery         = VARS_MAX_OPEN_QUERY
        MaxOpenQueryFactor   = VARS_MAX_OPEN_QUERY_FACTOR
        Machbase         = {
            HANDLE_LIMIT     = 2048
            PORT_NO          = VARS_MACH_LISTEN_PORT
            BIND_IP_ADDRESS  = VARS_MACH_LISTEN_HOST
        }
        Shell = {
            Listeners        = [ "tcp://${VARS_SHELL_LISTEN_HOST}:${VARS_SHELL_LISTEN_PORT}" ]
            IdleTimeout      = "5m"
        }
        Http = {
            Listeners        = [
                "unix://${VARS_HTTP_LISTEN_SOCK}",
                "tcp://${VARS_HTTP_LISTEN_HOST}:${VARS_HTTP_LISTEN_PORT}",
            ]
            WebDir           = VARS_UI_DIR
            EnableTokenAuth  = VARS_HTTP_ENABLE_TOKENAUTH
            DebugMode        = VARS_HTTP_DEBUG_MODE
            DebugLatency     = "${VARS_HTTP_DEBUG_LATENCY}"
            WriteBufSize     = VARS_HTTP_WRITEBUF_SIZE
            ReadBufSize      = VARS_HTTP_READBUF_SIZE
            Linger           = VARS_HTTP_LINGER
            KeepAlive        = VARS_HTTP_KEEPALIVE
            ReadHeaderTimeout = VARS_HTTP_READ_HEADER_TIMEOUT
            IdleTimeout       = VARS_HTTP_IDLE_TIMEOUT
            AllowStatz       = ["${VARS_HTTP_ALLOW_STATZ}"]
            StatzToken       = VARS_HTTP_STATZ_TOKEN
            QueryCypher      = VARS_HTTP_QUERY_CYPHER
        }
        Mqtt = {
            Listeners           = [
                "unix://${VARS_MQTT_LISTEN_SOCK}",
                "tcp://${VARS_MQTT_LISTEN_HOST}:${VARS_MQTT_LISTEN_PORT}",
            ]
            EnableTokenAuth     = VARS_MQTT_ENABLE_TOKENAUTH
            EnableTls           = VARS_MQTT_ENABLE_TLS
            MaxMessageSizeLimit = VARS_MQTT_MAXMESSAGE
            EnablePersistence   = VARS_MQTT_PERSISTENCE
        }
        PgWire = {
            Listeners           = [ "tcp://${VARS_PG_WIRE_LISTEN_HOST}:${VARS_PG_WIRE_LISTEN_PORT}" ]
            AllowLegacyCancel   = VARS_PG_WIRE_ALLOW_LEGACY_CANCEL
            MaxConns            = VARS_PG_WIRE_MAX_CONNS
            IdleTimeout         = VARS_PG_WIRE_IDLE_TIMEOUT
            IdleInTxTimeout     = VARS_PG_WIRE_IDLE_IN_TX_TIMEOUT
            WriteTimeout        = VARS_PG_WIRE_WRITE_TIMEOUT
        }
        Jwt = {
            AtDuration = flag("--jwt-at-expire", "5m")
            RtDuration = flag("--jwt-rt-expire", "60m")
            Secret     = flag("--jwt-secret", "")
        }
    }
}
