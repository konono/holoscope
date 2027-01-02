# 動作中でも矛盾のない DB の写しを、標準出力に書く
import os
import shutil
import sqlite3
import sys
import tempfile
import time

path = os.environ['DATABASE_PATH']
handle, copy = tempfile.mkstemp(dir=os.path.dirname(path), suffix='.partial')
try:
    source = sqlite3.connect(f'file:{path}?mode=rw', uri=True, timeout=30)
    target = sqlite3.connect(copy, isolation_level=None)
    source.backup(target)
    source.close()
    target.execute('PRAGMA journal_mode = DELETE')
    if len(sys.argv) > 1:
        # アプリのバックアップ (web/backup.go) と同じく、控えより先に期限が来るものを入れない
        limit = time.time() - max(0, int(sys.argv[1]) - 7) * 86400
        tables = {name for name, in target.execute("SELECT name FROM sqlite_master WHERE type = 'table'")}
        for table in tables & {'viewers', 'subscribers', 'exact_times'}:
            target.execute(f'DELETE FROM {table} WHERE at < ?', (limit,))
        if 'runner_state' in tables:
            target.execute("DELETE FROM runner_state WHERE key IN ('snapshot', 'catalog')")
        target.execute('VACUUM')
    if target.execute('PRAGMA integrity_check').fetchone() != ('ok',):
        sys.exit('the database is damaged')
    target.close()
    with open(copy, 'rb') as f:
        shutil.copyfileobj(f, sys.stdout.buffer)
finally:
    os.close(handle)
    os.unlink(copy)
