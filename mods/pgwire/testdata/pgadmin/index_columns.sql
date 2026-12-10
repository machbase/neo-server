SELECT * FROM (
SELECT  pg_catalog.pg_get_indexdef({idx} , 1 , true) AS column, 0 AS dummy
) tmp
ORDER BY dummy
