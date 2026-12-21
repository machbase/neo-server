/******************************************************************************
* Copyright of this product 2013-2023,
 * MACHBASE Corporation(or Inc.) or its subsidiaries.
 * All Rights reserved.
 ******************************************************************************/

#ifndef _MMI_ENGINE_H_
#define _MMI_ENGINE_H_

#define MACH_DATA_TYPE_UNKNOWN  (-1) /* 실행 전 미지정 메타데이터 */
#define MACH_DATA_TYPE_INT16    0
#define MACH_DATA_TYPE_INT32    1
#define MACH_DATA_TYPE_INT64    2
#define MACH_DATA_TYPE_DATETIME 3
#define MACH_DATA_TYPE_FLOAT    4
#define MACH_DATA_TYPE_DOUBLE   5
#define MACH_DATA_TYPE_IPV4     6
#define MACH_DATA_TYPE_IPV6     7
#define MACH_DATA_TYPE_STRING   8
#define MACH_DATA_TYPE_BINARY   9
#define MACH_DATA_TYPE_UINT16   10
#define MACH_DATA_TYPE_UINT32   11
#define MACH_DATA_TYPE_UINT64   12
#define MACH_DATA_TYPE_TEXT     13
#define MACH_DATA_TYPE_JSON     14
#define MACH_DATA_TYPE_DECIMAL  15
#define MACH_DATA_TYPE_VECTOR   16
#define MACH_DATA_TYPE_BOOLEAN  17
#define MACH_DATA_TYPE_DATE     18
#define MACH_DATA_TYPE_TIME     19
#define MACH_DATA_TYPE_LOCAL_TIMESTAMP 20
#define MACH_DATA_TYPE_MAX      21

typedef struct MachEngineDate
{
    int mYear;
    int mMonth;
    int mDay;
} MachEngineDate;

typedef struct MachEngineTime
{
    int mHour;
    int mMinute;
    int mSecond;
    int mNanosecond;
} MachEngineTime;

typedef struct MachEngineLocalTimestamp
{
    MachEngineDate mDate;
    MachEngineTime mTime;
} MachEngineLocalTimestamp;

#define MACH_ENGINE_NULLABLE_NO       0
#define MACH_ENGINE_NULLABLE_YES      1
#define MACH_ENGINE_NULLABLE_UNKNOWN  2

#define MACH_ENGINE_DECIMAL_SIZE 32
typedef struct MachEngineDecimal
{
    unsigned char mOpaque[MACH_ENGINE_DECIMAL_SIZE];
} MachEngineDecimal;

typedef struct MachEngineAppendVarStruct
{
    unsigned int    mLength;
    void*           mData;
} MachEngineAppendVarStruct;

/* VECTOR payload is an array of native FLOAT32 values.  The embedded
 * implementation canonicalizes it to the little-endian storage format. */
typedef struct MachEngineAppendVectorStruct
{
    unsigned int    mDimension;
    float*          mData;
} MachEngineAppendVectorStruct;

/*
 * mLength: length of IP value
 * if mLength is MACH_ENGINE_APPEND_IP_IPV4 or MACH_ENGINE_APPEND_IP_IPV6, mAddr is used
 */
typedef struct MachEngineAppendIPStruct
{
    unsigned char   mLength;
    unsigned char   mAddr[16];
    char*           mAddrString;
} MachEngineAppendIPStruct;
#define MACH_ENGINE_APPEND_IP_NULL 0        /* null */
#define MACH_ENGINE_APPEND_IP_IPV4 4        /* IPV4 value */
#define MACH_ENGINE_APPEND_IP_IPV6 6        /* IPV6 value */
#define MACH_ENGINE_APPEND_IP_STRING 255    /* string value */

/*
 * mTime: nano timestamp value or MACH_ENGINE_APPEND_DATETIME_STRING
 * if mTime is MACH_ENGINE_APPEND_DATETIME_STRING, mDateStr and mFormatStr are used 
 */
typedef struct MachEngineAppendDateTimeStruct
{
    long long   mTime;
    char*       mDateStr;
    char*       mFormatStr;
} MachEngineAppendDateTimeStruct;
#define MACH_ENGINE_APPEND_DATETIME_DEFAULT 0
#define MACH_ENGINE_APPEND_DATETIME_NOW -1       /* arrival time will be set as current time at server */
#define MACH_ENGINE_APPEND_DATETIME_STRING -2    /* string value */

typedef union MachEngineAppendParamData
{
    short                           mBoolean;
    int                             mDateDays;  /* days since 2000-01-01 */
    MachEngineLocalTimestamp        mLocalTimestamp;
    long long                       mTimeNanos; /* nanoseconds since midnight */
    short                           mShort;
    unsigned short                  mUShort;
    int                             mInteger;
    unsigned int                    mUInteger;
    long long                       mLong;
    unsigned long long              mULong;
    float                           mFloat;
    double                          mDouble;
    MachEngineAppendIPStruct        mIP;
    MachEngineAppendVarStruct       mVar;
    MachEngineAppendVarStruct       mVarchar;
    MachEngineAppendVarStruct       mText;
    MachEngineAppendVarStruct       mJson;
    MachEngineAppendVarStruct       mBinary;
    MachEngineAppendVarStruct       mBlob;
    MachEngineAppendVarStruct       mClob;
    MachEngineAppendDateTimeStruct  mDateTime;
    MachEngineDecimal*              mDecimal;
    MachEngineAppendVectorStruct    mVector;
} MachEngineAppendParamData;

typedef struct MachEngineAppendParam
{
    int                         mIsNull; /* 1: NULL, 0: NOT NULL*/
    MachEngineAppendParamData   mData;
} MachEngineAppendParam;

#define MACH_ENGINE_COLUMN_NAME_MAX_LENGTH 100
typedef struct MachEngineColumnInfo
{
    char    mColumnName[MACH_ENGINE_COLUMN_NAME_MAX_LENGTH+1];  /* column name */
    int     mColumnType;                                        /* column type */
    int     mColumnSize;                                        /* column size */
    int     mColumnLength;                                      /* length of fetched column value */
} MachEngineColumnInfo;

typedef struct MachEngineColumnInfoV2
{
    char    mColumnName[MACH_ENGINE_COLUMN_NAME_MAX_LENGTH+1];
    int     mColumnType;
    int     mPrecision;
    int     mScale;
    int     mNullable;
    int     mPrimary;
    int     mColumnLength;
} MachEngineColumnInfoV2;

typedef struct MachEngineParamInfo
{
    char    mParamName[MACH_ENGINE_COLUMN_NAME_MAX_LENGTH+1];
    int     mIsNamed;
    int     mType;
    int     mPrecision;
    int     mScale;
    int     mNullable;
} MachEngineParamInfo;

/* DECIMAL bind는 mVar에 canonical decimal 문자열을 지정한다. */
typedef union MachEngineBindParamData
{
    short                           mBoolean;
    MachEngineDate                  mDate;
    MachEngineLocalTimestamp        mLocalTimestamp;
    MachEngineTime                  mTime;
    short                           mShort;
    unsigned short                  mUShort;
    int                             mInteger;
    unsigned int                    mUInteger;
    long long                       mLong;
    unsigned long long              mULong;
    float                           mFloat;
    double                          mDouble;
    MachEngineAppendIPStruct        mIP;
    MachEngineAppendVarStruct       mVar;
    MachEngineAppendDateTimeStruct  mDateTime;
    MachEngineAppendVectorStruct    mVector;
} MachEngineBindParamData;

typedef struct MachEngineBindParam
{
    int                         mType;
    int                         mIsNull;
    MachEngineBindParamData     mData;
} MachEngineBindParam;

#define MACH_OPT_NONE            (0)
#define MACH_OPT_SIGHANDLER_MASK (3)
#define MACH_OPT_SIGHANDLER_ON   (0)
#define MACH_OPT_SIGHANDLER_OFF  (1)
#define MACH_OPT_SIGINT_OFF      (2)

/**
 * @brief Initialize DB Handle
 * @param [in] aHomePath the path of machbase home
 * @param [in] aPortNo the port number of machbase server, it takes effect only when aPortNo > 0
 * @param [in] aOpt MACH_OPT_XXXX options can be bitwise-ored)
 * @param [out] aEnvHandle to be allocated
 */
int MachInitialize(char* aHomePath, int aPortNo, int aOpt, void** aEnvHandle);

/**
 * Finalize DB Handle
 * aEnvHandle will be freed
 */
void MachFinalize(void* aEnvHandle);
void MachGC(void);

/**
 * @brief create and destroy machbase database
 */
int MachCreateDB(void* aEnvHandle);
int MachDestroyDB(void* aEnvHandle);

/**
 * return 1 if DB is create, otherwise return 0
 */
int MachIsDBCreated(void* aEnvHandle);

int MachRestoreDB(void* aEnvHandle, char* aDBPath);

/**
 * @brief startup machbase DB
 */
int MachStartupDB(void* aEnvHandle);

/**
 * @brief shutdown machbase DB
 */
int MachShutdownDB(void* aEnvHandle);

/**
 * @brief connect machbase DB
 */
int MachConnect(void*  aEnvHandle,
                char*  aUserName,
                char*  aPassword,
                void** aConHandle);

int MachConnectWithTimezone(void*  aEnvHandle,
                            char*  aUserName,
                            char*  aPassword,
                            char*  aDatabaseName,
                            char*  aTimezone,
                            void** aConHandle);

int MachConnectEx(void*  aEnvHandle,
                  char*  aUserName,
                  char*  aPassword,
                  char*  aDatabase,
                  void** aConHandle);

/**
 * connect w/o password
 */
int MachConnectNoAuth(void*  aEnvHandle,
                      char*  aUserName,
                      void** aConHandle);

int MachConnectNoAuthWithTimezone(void*  aEnvHandle,
                                  char*  aUserName,
                                  char*  aDatabaseName,
                                  char*  aTimezone,
                                  void** aConHandle);

int MachConnectNoAuthEx(void*  aEnvHandle,
                        char*  aUserName,
                        char*  aDatabase,
                        void** aConHandle);

int MachSetCurrentDatabase(void* aConHandle, char* aDatabase);
int MachGetCurrentDatabase(void* aConHandle, char* aBuffer, int aBufferSize);

/**
 * @brief disconnect machbase DB
 * @details A call with a valid connection consumes the connection handle even
 * if cleanup returns an error. Clear the caller's handle after the call;
 * do not disconnect again, reuse it, or query its error state.
 * @return 0 on successful cleanup, otherwise a cleanup error code. A nonzero
 * return does not make the consumed handle valid again.
 */
int MachDisconnect(void* aConHandle);

/**
 * @brief Cancel Session execution 
 */
int MachCancel(void* aConHandle);


/*
 * DB user authentification
 * return value is 0 or error code,
 * 0: id and password are correct
 * 2080: user does not exist
 * 2081: password is not correct
 */
int MachUserAuth(void* aEnvHandle,
                 char* aUserName,
                 char* aPassword);

/**
 * These functions retrieve the error code and error message after error occurs.
 * It must be called after MachInitialize() success.
 * @param [in] env handle or stmt handle
 * @return error code / error msg
 */
int MachErrorCode(void* aHandle);
char* MachErrorMsg(void* aHandle);
/* 오류가 없으면 00000, 증명할 수 없는 위치와 번호는 0이다. */
const char *MachErrorSQLState(void *aHandle);
int MachErrorPosition(void *aHandle);
int MachErrorColumn(void *aHandle);
int MachErrorParameter(void *aHandle);

/**
 * @brief get current connected handle count
 */
int MachGetConnectionCount(void* aEnvHandle);

/* Express 저장소의 마지막 성공 측정 상태. GiB = 1024^3 bytes. */
#define MACH_EXPRESS_STORAGE_NOT_APPLICABLE 0
#define MACH_EXPRESS_STORAGE_UNMEASURED     1
#define MACH_EXPRESS_STORAGE_NORMAL         2
#define MACH_EXPRESS_STORAGE_WARNING        3  /* 기준 이상, 조회 제한 이하 */
#define MACH_EXPRESS_STORAGE_EXCEEDED       4  /* 조회 제한 초과 */

typedef struct MachEngineExpressStorageStatus
{
    int                mState;
    int                mIsLowerBound; /* 조기 종료 시 1 */
    unsigned long long mMeasuredBytes;
    long long          mMeasuredAt;   /* UTC Unix 초. 측정값이 없으면 0 */
} MachEngineExpressStorageStatus;

/* MachStartupDB 성공 후 호출한다. 성공은 0, 오류 시 출력은 갱신하지 않는다. */
int MachGetExpressStorageStatus(void* aEnvHandle, MachEngineExpressStorageStatus* aStatus);

typedef struct MachEngineExpressStorageStatusV2
{
    MachEngineExpressStorageStatus mStatus;
    unsigned long long mBaseBytes;
    unsigned long long mTraceWarningBytes;
    unsigned long long mLimitBytes;
} MachEngineExpressStorageStatusV2;

int MachGetExpressStorageStatusV2(void* aEnvHandle, MachEngineExpressStorageStatusV2* aStatus);

/*************************SQL Function*********************************/

/**
 * @brief allocate and free statement
 */
int MachAllocStmt(void* aConHandle, void** aMachStmt);
int MachFreeStmt(void* aMachStmt);

/**
 * @brief prepare statement
 * @param [in] aMachStmt statement handle
 * @param [in] aSQL SQL string to prepare
 */
int MachPrepare(void* aMachStmt, char* aSQL);

/**
 * @brief execute statement 
 * @param [in] aMachStmt statement handle
 */
int MachExecute(void* aMachStmt);
int MachExecuteClean(void* aMachStmt);

/**
 * @brief direct execute
 * @param [in] aSQL SQL string
 */
int MachDirectExecute(void* aMachStmt, char* aSQL);

/**
 * It must be called after the statement is PREPARED or APPEND_OPEN
 * @param [out] aStmtType stmt type to be stored
 *
 * Statement type values are stable protocol identifiers and are never reused.
 * DDL: 1-29
 * BACKUP/RESTORE/MOUNT: 100-108
 * DCL/ALTER SYSTEM/TRANSACTION CONTROL: 256-282, 489, 497-499
 * SELECT: 512
 * INSERT: 513
 * DELETE: 514-518
 * INSERT_SELECT: 519
 * UPDATE: 520
 * DESC: 521
 * EXEC_ROLLUP: 1000-1004
 * APPEND: 2000
 */
int MachStmtType(void* aMachStmt, int* aStmtType);

/**
 * @brief retrieve the number of result rows
 * @param [in] aMachStmt statement handle
 * @param [out] aEffectRows number of results rows to be stored
 */
int MachEffectRows(void* aMachStmt, unsigned long long* aEffectRows);

/**
 * @brief fetch the result from executed SELECT query
 * @param [in] aMachStmt statement handle
 * @param [out] aFetchEnd 0 if record exists, otherwise 1
 */
int MachFetch(void* aMachStmt, int* aFetchEnd);

/**
 * retrieve the number of columns
 * @param [in] aMachStmt statement handle
 * @param [out] aColumnCount the result to be stored
 */
int MachColumnCount(void* aMachStmt, int* aColumnCount);

/**
 * @brief retrieve the column information from fetched row
 * @param [in] aMachStmt statement handle
 * @param [in] aColumnIndex column index (start at 0)
 * @param [out] aColumnName column name to be stored
 * @param [in] aBufSize size of aColumName
 * @param [out] aType column type
 * @param [out] aSize column size 
 * @param [out] aColumnLength length of column value
 * @param [out] aColumnInfo data structure for column information
 */
int MachColumnName(void* aMachStmt, int aColumnIndex, char* aColumnName, int aColumnNameBufSize);
int MachColumnType(void* aMachStmt, int aColumnIndex, int* aColumnType, int* aColumnSize);
int MachColumnLength(void* aMachStmt, int aColumnIndex, int* aColumnLength);
int MachColumnInfo(void* aMachStmt, int aColumnIndex, MachEngineColumnInfo* aColumnInfo);
int MachColumnInfoV2(void* aMachStmt, int aColumnIndex, MachEngineColumnInfoV2* aColumnInfo);

/**
 * @brief retrieve the column value from fetched row
 * @param [in] aMachStmt statement handle
 * @param [in] aColumnIndex column index
 * @param [out] aDest column value to be stored
 * @param [out] aIsNull 1 if the column value is NULL, otherwise 0
 */
int MachColumnData(void* aMachStmt, int aColumnIndex, void* aDest, int aBufSize, char* aIsNull);

/**
 * @brief retrieve the column value by column type
 */
int MachColumnDataBoolean(void* aMachStmt, int aColumnIndex, int* aDest, char* aIsNull);
int MachColumnDataDate(void* aMachStmt, int aColumnIndex, MachEngineDate* aDest, char* aIsNull);
int MachColumnDataLocalTimestamp(void* aMachStmt, int aColumnIndex, MachEngineLocalTimestamp* aDest, char* aIsNull);
int MachColumnDataTime(void* aMachStmt, int aColumnIndex, MachEngineTime* aDest, char* aIsNull);
int MachColumnDataInt16(void* aMachStmt, int aColumnIndex, short* aDest, char* aIsNull);
int MachColumnDataInt32(void* aMachStmt, int aColumnIndex, int* aDest, char* aIsNull);
int MachColumnDataInt64(void* aMachStmt, int aColumnIndex, long long* aDest, char* aIsNull);
int MachColumnDataUInt16(void* aMachStmt, int aColumnIndex, unsigned short* aDest, char* aIsNull);
int MachColumnDataUInt32(void* aMachStmt, int aColumnIndex, unsigned int* aDest, char* aIsNull);
int MachColumnDataUInt64(void* aMachStmt, int aColumnIndex, unsigned long long* aDest, char* aIsNull);
int MachColumnDataDateTime(void* aMachStmt, int aColumnIndex, long long* aDest, char* aIsNull);
int MachColumnDataFloat(void* aMachStmt, int aColumnIndex, float* aDest, char* aIsNull);
int MachColumnDataDouble(void* aMachStmt, int aColumnIndex, double* aDest, char* aIsNull);
int MachColumnDataIPV4(void* aMachStmt, int aColumnIndex, void* aDest, char* aIsNull);
int MachColumnDataIPV6(void* aMachStmt, int aColumnIndex, void* aDest, char* aIsNull);
int MachColumnDataString(void* aMachStmt, int aColumnIndex, char* aDest, int aBufSize, char* aIsNull);
int MachColumnDataBinary(void* aMachStmt, int aColumnIndex, void* aDest, int aBufSize, char* aIsNull);
int MachColumnDataDecimal(void* aMachStmt, int aColumnIndex, char* aDest, int aBufSize, char* aIsNull);
int MachColumnDataVector(void* aMachStmt, int aColumnIndex, float* aDest,
                         unsigned int aMaxDimension,
                         unsigned int* aDimension, char* aIsNull);

int MachDecimalFromString(void* aMachStmt, MachEngineDecimal* aDecimal, char* aValue, int aLength);
int MachDecimalFromInt64(void* aMachStmt, MachEngineDecimal* aDecimal, long long aValue);
int MachDecimalFromUInt64(void* aMachStmt, MachEngineDecimal* aDecimal, unsigned long long aValue);
int MachDecimalFromDouble(void* aMachStmt, MachEngineDecimal* aDecimal, double aValue);
int MachDecimalSetNull(void* aMachStmt, MachEngineDecimal* aDecimal);

/**
 * @brief bind value on bind variable in prepared statement
 * @param [in] aMachStmt statement handle
 * @param [in] aParamNo bind variable index
 * @param [in] aValue bind value
 */
int MachBindBoolean(void* aMachStmt, int aParamNo, int aValue);
int MachBindDate(void* aMachStmt, int aParamNo, const MachEngineDate* aValue);
int MachBindLocalTimestamp(void* aMachStmt, int aParamNo, const MachEngineLocalTimestamp* aValue);
int MachBindTime(void* aMachStmt, int aParamNo, const MachEngineTime* aValue);
int MachBindInt32(void* aMachStmt, int aParamNo, int aValue);
int MachBindInt64(void* aMachStmt, int aParamNo, long long aValue);
int MachBindDouble(void* aMachStmt, int aParamNo, double aValue);
int MachBindString(void* aMachStmt, int aParamNo, char* aValue, int aLength);
int MachBindBinary(void* aMachStmt, int aParamNo, void* aValue, int aLength);
int MachBindNull(void* aMachStmt, int aParamNo);
int MachBindParam(void* aMachStmt, int aParamNo, MachEngineBindParam* aParam);
int MachBindParamByName(void* aMachStmt,
                        char* aParamName,
                        int aParamNameLength,
                        MachEngineBindParam* aParam);
int MachParamCount(void* aMachStmt, int* aParamCount);
int MachParamInfo(void* aMachStmt, int aParamNo, MachEngineParamInfo* aParamInfo);

int MachGetGeneratedRowID(void* aMachStmt,
                          unsigned long long* aRowID,
                          int* aHasValue);

/**
 * @brief EXPLAIN query
 * @param [in] aMachStmt statement handle
 * @param [out] aBuffer EXPLAIN result will be set
 * @param [in] aBufSize sepcifies the size of aBuffer
 * @param [in] aExplainMode (0: explain only, 1: explain full)
 */
int MachExplain(void* aMachStmt, char* aBuffer, int aBufSize, int aExplainMode);

/*************************Append Function*********************************/

/**
 * Append functions are used to to insert data in fast manner.
 * MachAppendOpen should be called before Append data,
 * MachAppendClose should be called when Append is finished.
 * @param [in] aMachStmt statement handle
 * @param [in] aTableName target table
 * @param [out] aAppendSuccessCount success count
 * @param [out] aAppendFailureCount failure count
 */
int MachAppendOpen(void* aMachStmt, char* aTableName);
int MachAppendClose(void* aMachStmt,
                    unsigned long long* aAppendSuccessCount,
                    unsigned long long* aAppendFailureCount);

/**
 * @brief Append data
 * @details the value of _ARRIVAL_TIME must be set in append buffer to append on LOG tables.
 * @param [in] aMachStmt statement handle
 * @param [in] aAppendParamArr append buffer which contains data to append
 */
int MachAppendData(void* aMachStmt, MachEngineAppendParam* aAppendParamArr);

unsigned long long MachSessionID(void* aConHandle);

#endif
