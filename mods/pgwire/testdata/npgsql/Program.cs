// Npgsql compatibility checks against the pgwire listener.
// Usage: dotnet run -- "<connection string>"
// Prints one "PASS|name|detail" or "FAIL|name|error" line per check.
using System.Net;
using Npgsql;
using NpgsqlTypes;

var failures = 0;
var dataSource = NpgsqlDataSource.Create(args[0]);
await using var conn = await dataSource.OpenConnectionAsync();

async Task Check(string name, Func<Task<object>> fn)
{
    try
    {
        var detail = await fn();
        Console.WriteLine($"PASS|{name}|{detail}");
    }
    catch (Exception e)
    {
        failures++;
        var code = e is PostgresException pe ? pe.SqlState + " " : "";
        Console.WriteLine($"FAIL|{name}|{code}{e.GetType().Name}: {e.Message}".Replace("\n", " "));
    }
}

async Task<int> Exec(string sql, params object[] args)
{
    await using var cmd = new NpgsqlCommand(sql, conn);
    foreach (var a in args)
    {
        cmd.Parameters.Add(new NpgsqlParameter { Value = a ?? DBNull.Value });
    }
    return await cmd.ExecuteNonQueryAsync();
}

foreach (var t in new[] { "drv_npg", "drv_npg_tag" })
{
    try { await Exec($"DROP TABLE {t}"); } catch (PostgresException) { }
}
var t0 = new DateTime(2024, 5, 6, 7, 8, 9, DateTimeKind.Utc).AddTicks(1234560);

await Check("server_version", () => Task.FromResult<object>(conn.PostgreSqlVersion));

await Check("create tables", async () =>
{
    await Exec("CREATE TABLE drv_npg (id INTEGER, name VARCHAR(20), v DOUBLE, ts DATETIME, ip IPV4, js JSON, bin BINARY, l LONG, s SHORT, f FLOAT)");
    await Exec("CREATE TAG TABLE drv_npg_tag (name VARCHAR(40) PRIMARY KEY, time DATETIME BASETIME, value DOUBLE SUMMARIZED)");
    return "";
});

await Check("insert with params", async () =>
    await Exec("INSERT INTO drv_npg VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
        1, "alpha", 1.5, t0, IPAddress.Parse("10.0.0.1"), "{\"a\":1}", new byte[] { 1, 2, 3 }, (1L << 53) + 1, (short)7, 0.25f));

await Check("insert nulls", async () =>
    await Exec("INSERT INTO drv_npg VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
        2, null, null, null, null, null, null, null, null, null));

await Check("select types", async () =>
{
    await using var cmd = new NpgsqlCommand("SELECT id, name, v, ts, ip, js, bin, l, s, f FROM drv_npg WHERE id = $1", conn);
    cmd.Parameters.Add(new NpgsqlParameter { Value = 1 });
    await using var r = await cmd.ExecuteReaderAsync();
    if (!await r.ReadAsync()) throw new Exception("no row");
    if (r.GetInt32(0) != 1 || r.GetString(1) != "alpha" || r.GetDouble(2) != 1.5) throw new Exception("bad scalar values");
    if (r.GetDateTime(3) != t0) throw new Exception($"ts {r.GetDateTime(3):o}");
    if (r.GetFieldValue<IPAddress>(4).ToString() != "10.0.0.1") throw new Exception($"ip {r.GetValue(4)}");
    if (r.GetString(5) != "{\"a\":1}") throw new Exception($"js {r.GetString(5)}");
    if (!r.GetFieldValue<byte[]>(6).SequenceEqual(new byte[] { 1, 2, 3 })) throw new Exception("bin");
    if (r.GetInt64(7) != (1L << 53) + 1 || r.GetInt16(8) != 7 || r.GetFloat(9) != 0.25f) throw new Exception("bad numbers");
    return string.Join(",", Enumerable.Range(0, r.FieldCount).Select(i => r.GetDataTypeName(i)));
});

await Check("select nulls", async () =>
{
    await using var cmd = new NpgsqlCommand("SELECT name, v, ts, ip FROM drv_npg WHERE id = 2", conn);
    await using var r = await cmd.ExecuteReaderAsync();
    await r.ReadAsync();
    for (var i = 0; i < r.FieldCount; i++)
    {
        if (!r.IsDBNull(i)) throw new Exception($"column {i} is not null");
    }
    return "";
});

await Check("prepared statement", async () =>
{
    await using var cmd = new NpgsqlCommand("SELECT name FROM drv_npg WHERE id = $1", conn);
    var p = new NpgsqlParameter<int> { TypedValue = 1 };
    cmd.Parameters.Add(p);
    await cmd.PrepareAsync();
    var a = await cmd.ExecuteScalarAsync();
    p.TypedValue = 2;
    var b = await cmd.ExecuteScalarAsync();
    if ((string)a != "alpha" || b != DBNull.Value) throw new Exception($"{a} {b}");
    return a;
});

await Check("batch insert (tag table)", async () =>
{
    await using var batch = new NpgsqlBatch(conn);
    for (var i = 0; i < 100; i++)
    {
        var c = new NpgsqlBatchCommand("INSERT INTO drv_npg_tag VALUES ($1, $2, $3)");
        c.Parameters.Add(new NpgsqlParameter { Value = "sensor-1" });
        c.Parameters.Add(new NpgsqlParameter { Value = t0.AddSeconds(i) });
        c.Parameters.Add(new NpgsqlParameter { Value = i * 1.5 });
        batch.BatchCommands.Add(c);
    }
    await batch.ExecuteNonQueryAsync();
    await using var cmd = new NpgsqlCommand("SELECT count(*) FROM drv_npg_tag WHERE name = $1", conn);
    cmd.Parameters.Add(new NpgsqlParameter { Value = "sensor-1" });
    return await cmd.ExecuteScalarAsync();
});

await Check("transaction commit/rollback", async () =>
{
    await using (var tx = await conn.BeginTransactionAsync())
    {
        await Exec("INSERT INTO drv_npg (id, name) VALUES ($1, $2)", 3, "tx");
        await tx.CommitAsync();
    }
    await using (var tx = await conn.BeginTransactionAsync())
    {
        await tx.RollbackAsync();
    }
    await using var cmd = new NpgsqlCommand("SELECT name FROM drv_npg WHERE id = 3", conn);
    return await cmd.ExecuteScalarAsync();
});

await Check("error then recover", async () =>
{
    string code = null;
    try
    {
        await Exec("SELECT * FROM no_such_table");
    }
    catch (PostgresException e)
    {
        code = e.SqlState;
    }
    await using var cmd = new NpgsqlCommand("SELECT count(*) FROM drv_npg", conn);
    return $"{code} {await cmd.ExecuteScalarAsync()}";
});

await Check("binary COPY import", async () =>
{
    await using (var w = await conn.BeginBinaryImportAsync("COPY drv_npg_tag (name, time, value) FROM STDIN (FORMAT BINARY)"))
    {
        for (var i = 0; i < 1000; i++)
        {
            await w.StartRowAsync();
            await w.WriteAsync("sensor-2", NpgsqlDbType.Varchar);
            await w.WriteAsync(t0.AddMilliseconds(i), NpgsqlDbType.TimestampTz);
            await w.WriteAsync((double)i, NpgsqlDbType.Double);
        }
        return await w.CompleteAsync();
    }
});

await Check("text COPY export", async () =>
{
    using var r = await conn.BeginTextExportAsync("COPY (SELECT name, value FROM drv_npg_tag WHERE name = 'sensor-2') TO STDOUT (FORMAT CSV)");
    var lines = 0;
    string first = null;
    while (await r.ReadLineAsync() is { } line)
    {
        first ??= line;
        lines++;
    }
    if (lines != 1000) throw new Exception($"{lines} lines");
    return first;
});

await Check("data source pool", async () =>
{
    var tasks = Enumerable.Range(0, 8).Select(async i =>
    {
        await using var cmd = dataSource.CreateCommand("SELECT count(*) FROM drv_npg_tag WHERE value > $1");
        cmd.Parameters.Add(new NpgsqlParameter { Value = (double)i });
        return await cmd.ExecuteScalarAsync();
    });
    return string.Join(",", await Task.WhenAll(tasks));
});

foreach (var t in new[] { "drv_npg", "drv_npg_tag" })
{
    try { await Exec($"DROP TABLE {t}"); } catch (PostgresException) { }
}
Console.WriteLine($"DONE|failures|{failures}");
return failures == 0 ? 0 : 1;
