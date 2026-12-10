SELECT
    db.oid AS did, db.oid, db.datname AS name, db.dattablespace AS spcoid,
    spcname, datallowconn, pg_catalog.pg_encoding_to_char(encoding) AS encoding,
    pg_catalog.pg_get_userbyid(datdba) AS datowner, db.datcollate, db.datctype,
    datconnlimit, datlocale AS daticulocale, datlocale AS datbuiltinlocale, daticurules, datcollversion,
    CASE WHEN datlocprovider = 'i' THEN 'icu' WHEN datlocprovider = 'b' THEN 'builtin'
    ELSE 'libc' END datlocaleprovider,
    pg_catalog.has_database_privilege(db.oid, 'CREATE') AS cancreate,
    pg_catalog.current_setting('default_tablespace') AS default_tablespace,
    descr.description AS comments, db.datistemplate AS is_template,
        CASE WHEN db.datname = pg_catalog.current_database() THEN
        (SELECT pg_catalog.string_agg(
            pg_catalog.array_to_string(defaclacl::text[], ', '), ', '
            ORDER BY defaclrole)
         FROM pg_catalog.pg_default_acl
         WHERE defaclnamespace = 0::OID AND defaclobjtype = 'r')
    END AS tblacl,
        CASE WHEN db.datname = pg_catalog.current_database() THEN
        (SELECT pg_catalog.string_agg(
            pg_catalog.array_to_string(defaclacl::text[], ', '), ', '
            ORDER BY defaclrole)
         FROM pg_catalog.pg_default_acl
         WHERE defaclnamespace = 0::OID AND defaclobjtype = 'S')
    END AS seqacl,
        CASE WHEN db.datname = pg_catalog.current_database() THEN
        (SELECT pg_catalog.string_agg(
            pg_catalog.array_to_string(defaclacl::text[], ', '), ', '
            ORDER BY defaclrole)
         FROM pg_catalog.pg_default_acl
         WHERE defaclnamespace = 0::OID AND defaclobjtype = 'f')
    END AS funcacl,
        CASE WHEN db.datname = pg_catalog.current_database() THEN
        (SELECT pg_catalog.string_agg(
            pg_catalog.array_to_string(defaclacl::text[], ', '), ', '
            ORDER BY defaclrole)
         FROM pg_catalog.pg_default_acl
         WHERE defaclnamespace = 0::OID AND defaclobjtype = 'T')
    END AS typeacl,
    pg_catalog.array_to_string(datacl::text[], ', ') AS acl
FROM pg_catalog.pg_database db
    LEFT OUTER JOIN pg_catalog.pg_tablespace ta ON db.dattablespace=ta.OID
    LEFT OUTER JOIN pg_catalog.pg_shdescription descr ON (
        db.oid=descr.objoid AND descr.classoid='pg_database'::regclass
    )
WHERE
    db.oid = 1073741823::OID


ORDER BY datname
