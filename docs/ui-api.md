
# User Interface API

All user interface API are authorizing client with JWT based authentication.

File API paths remain workspace-relative: `/web/api/files/a.txt` maps to JSH
`/work/a.txt`, not to the JSH system root. See
[workspace filesystem](./workspace-filesystem.md) for mount configuration,
runtime visibility, and compatibility notes.

## Prometheus metrics

`GET /debug/metrics` is subject to the debug endpoint's IP allowlist. IPv4
loopback (`127.0.0.1`) is allowed; other remote IP addresses must match an
address configured with `--http-allow-statz`.

When `--http-statz-token` is nonempty, requests must also supply
`Authorization: Bearer <token>`. Leading and trailing whitespace is removed
from the configured token. An empty token disables bearer authentication, but
does not bypass the IP allowlist.

The token is process-wide. Starting another HTTP server successfully replaces
it for all HTTP servers in the process, including when its configured token is
empty; stopping a server does not restore the previous token. A failed start
does not change the token.

## Request cancellation

Disconnecting a client cancels request-scoped database operations, watch
streams, and RPC operations that honor their context. Waiting for an available
database pool connection and for an append queue slot is cancellable. The
database client's underlying network connection establishment may not stop
immediately when canceled.

Cancellation does not roll back rows already inserted or queued for append;
queued append rows can still be written by the shared worker. Accepted
background backups continue independently of the HTTP request.

## HTTP connection timeouts

`--http-read-header-timeout` defaults to `10s` and limits the total time to
read request headers; receiving individual bytes does not reset this limit.
`--http-idle-timeout` defaults to `2m` and limits waiting for the
next request on an HTTP keep-alive connection. Set either to `0` to disable
that timeout. Negative or invalid values prevent startup. Duration values use
integer `ms`, `s`, `m`, or `h` units; unitless integers are nanoseconds.

These defaults also apply when the fields are omitted from a custom server
configuration. A custom configuration must reference the flags explicitly
to accept command-line overrides. These settings are distinct from the
`--http-keepalive` TCP socket option. They do not limit request bodies,
active responses, SSE streams, or upgraded WebSockets. A slow request body
can still retain resources, including a database connection. Reverse proxies
may enforce separate limits, and existing clients may need to reconnect when
an idle HTTP connection closes.

## HTTP server shutdown

Shutdown stops accepting new requests, closes upgraded connections (including
terminal, console, MQTT and proxied WebSockets), and gives active HTTP requests
up to three seconds to finish. Forced closure of remaining HTTP connections is
then initiated. Handlers that do not respond to cancellation may continue
unwinding after this deadline. Upgraded connections may close without a
WebSocket close frame.

## Terminal WebSocket

`GET /web/api/term/:term_id/data?token=<access-token>` upgrades to a WebSocket.
Terminal output uses binary frames; termination and error notifications use text
frames. Each output stream retains its own byte order, but stdout and stderr
have no guaranteed ordering relative to each other.

The connection closes if a WebSocket write takes more than 30 seconds or an
input message cannot be handed to the SSH input worker within 30 seconds.
Disconnecting the client also interrupts the SSH session, including a blocked
input write.

## LOGIN

### POST /web/api/login

- `LoginReq`
```json
{
    "loginName": "id",
    "password": "password"
}
```

- `LoginRsp`
```json
{
    "success": true,
    "accessToken": "jwt access token",
    "refreshToken": "jwt refresh token",
    "reason": "string",
    "elapse": "string",
    "server": {
        "version": "v2.0.0"
    }
}
```

### POST /web/api/relogin

The request uses the access token in the `Authorization` header and the refresh
token in the body. An expired access token is accepted for this endpoint if its
signature and purpose are valid. Access and refresh tokens are not interchangeable.

Each successful refresh replaces the refresh token. The previous token cannot
be reused, including by concurrent requests; clients must coordinate refreshes
and save both returned tokens. Refresh tokens expire and are kept in memory,
so restarting the server requires a new login. Tokens issued before token-purpose
validation was introduced also require a new login.

The web UI coordinates tabs with Web Locks when available. Without Web Locks,
it waits up to three seconds after a rejected refresh for another tab to save a
rotation from the same login. If the winning request takes longer, the rejected
tab can still require a new login.

- `ReLoginReq`

```json
{
    "refreshToken": "refresh token that was issued by 'login'"
}
```

- `ReLoginRsp`

```json
{
    "success": true,
    "accessToken": "jwt access token",
    "refreshToken": "jwt refresh token",
    "reason": "string",
    "elapse": "string",
    "server": {
        "version": "v2.0.0"
    }
}
```

### POST /web/api/logout

Logout invalidates the current refresh token for the supplied token's login
session, even if the supplied token has already been rotated. An expired
refresh token can be used for this purpose only with a valid access token for
the same login session. An existing access token remains valid until it expires.

- `LogoutReq`:

```json
{
    "refreshToken": "refresh token that was issued by 'login'"
}
```

### GET /web/api/check

- `LoginCheckRsp`
```json
{
    "success": true,
    "reason": "string",
    "elapse": "string",
    "experimentMode": true,
    "recents": [{"ReferenceGroup, omitempty"}],
    "references":[{"ReferenceGroup, omitempty"}],
    "shells": [{"ShellDefinition, omitempty"}]
}
```

- `ReferenceGroup`
```json
{
    "label": "group name",
    "items":[{"ReferenceItem"}]
}
```

- `ReferenceItem`
```json
{
    "type": "type",
    "title": "display title",
    "address": "url address",
    "target": "brower link target, omitempty"
}
```

- type: `url`, `wrk`, `tql`, `sql`
- address: if address has prefix `serverfiel://<path>` it points a server side file, 
  otherwise external web url that starts with `https://`


- `ShellDefinition`
```json
{
    "id": "shell definition id (uuid)",
    "type": "type",
    "icon": "icon name, omitempty",
    "label": "display name",
    "theme": "theme name, omitempty",
    "command": "terminal shell command, omitempty",
    "attributes": [
        { "removable": true },
        { "cloneable": true },
        { "editable": true }
    ]
}
```

- types

| type | description      |
|:-----| :------------    |
| sql  | sql editor       |
| tql  | tql editor       |
| wrk  | workspace editor |
| taz  | tag analyzer     |
| term | terminal         |

## SERVER EVENTS

### ws:/web/api/console/:console_id/data

Web socket for the bi-directional messages

- message type

```json
{
    "type": "type(see below)",
    "ping": {
        "tick": 1234
    },
    "log": {
        "level": "INFO",
        "message": "log message"
    }
}
```

| type           |  fields          | description        |
|:---------------| :----------------| :------------------|
| `ping`         |                  | ping message       |
|                | `ping.tick`      | any integer number, server will repond with the same number that client sends |
| `log`          | `log.level`      | log level `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR`|
|                | `log.message`    | log message        |


## TQL & Worksapce

**Content-types of TQL**

| Header <br/>`Content-Type` | Header <br/>`X-Chart-Type` |          Content            |
|:--------------------------:| :-------------------------:| :-------------------------- |
| text/html                  | "echart"                   | Full HTML (echart) <br/>ex) It may be inside of `<iframe>`|
| text/html                  | -                          | Full HTML <br/>ex) It may be inside of `<iframe>` |
| text/csv                   | -                          | CSV                         |
| text/markdown              | -                          | Markdown                    |
| application/json           | "echart"                   | JSON (echart data)          |
| application/json           | -                          | JSON                        |
| application/xhtml+xml      | -                          | HTML Element, ex) `<div>...</div>` |


### GET /web/api/tql/*path

Run the tql of the path, refer the section of 'Content-types of TQL' for the response

### POST /web/api/tql/*path

Run the tql of the path, refer the section of 'Content-types of TQL' for the response

### POST /web/api/tql

Post tql script as content payload, server will response the execution result.
refer the section of 'Content-types of TQL' for the response

### POST /web/api/md

Post markdown as content payload, sever will response the rendering result in xhtml

## GET,POST /web/machbase

It works as same as `/db/query` API, the difference is the way of authentication.
The `/db/query` authorize the client by API Token (for client applications).
But `/web/machbase` checks JWT (for human interactions).


## GET,POST /web/api/files/*path

- file types and content-type

| file type | Content-Type             |
|:----------|:-------------------------|
| .sql      | text/plain               |
| .tql      | text/plain               |
| .taz      | application/json         |
| .wrk      | application/json         |
| unknown   | application/octet-stream |

### GET /web/api/files/*path

Returns the content of the file if the path is pointing a file.

Returns Dir entries if the path is pointing a directory.

- `Entry`

```json
{
    "isDir": true,
    "name": "name",
    "content": "bytes array, if the entry is a file",
    "children": [{"SubEntry, if the entry is a directory"}],
}
```

- `SubEntry`

```json
{
    "isDir": true,
    "name": "name",
    "type": "type",
    "size": 1234,
    "lastModifiedUnixMillis": 169384757
}
```

### POST /web/api/files/*path

- if the `path` points a file, it will write the payload content into the file.

  File content is streamed directly into the destination, truncating an existing
  file before the upload completes. Readers can observe partial content, and
  an interrupted or failed write can leave an empty or partial file. Clients
  must coordinate concurrent writes to the same file.

- if the `path` is a directory and request with no content, it will create a empty directory.
  and returns the `Entry` of the directory

- if the `path` is a directory and payload is json of `GitCloneReq`,
  it will clone the remote git repository to the `path` and returns `Entry` of the directory.

`GitCloneReq`

```json
{
    "command": "clone",
    "url": "https://github.com/machbase/neo-samples.git"
}
```

- `command` : `clone`, `pull`

### PUT /web/api/files/*path

Rename(move) a file (or a directory).

`RenameReq`

```json
{
    "destination": "target path",
}
```

This api returns status code `200 OK` if the operation has done successfully.


### DELETE /web/api/files/*path

Delete the file at the `path`, if the path is pointing a directory and is not empty, it will return error.


## GET /web/api/license

```json
{
    "success": true,
    "reason": "success or error reason",
    "elapse": "elapse time",
    "data": {
        "id": "license id",
        "type": "type",
        "customer": "customer",
        "project": "project",
        "countryCode": "country code",
        "installDate": "installation date",
        "issueDate": "license issue date"
    }
}
```

## POST /web/api/license

Install license file
