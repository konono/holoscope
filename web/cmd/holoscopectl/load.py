# 標準入力の DB を確かめてから、今の DB と入れ替える。アプリは先に止めておく
import os
import shutil
import sqlite3
import sys
import tempfile

path = os.environ['DATABASE_PATH']
handle, new = tempfile.mkstemp(dir=os.path.dirname(path), suffix='.partial')
try:
    with open(handle, 'wb') as f:
        shutil.copyfileobj(sys.stdin.buffer, f)
        f.flush()
        os.fsync(f.fileno())
    db = sqlite3.connect(f'file:{new}?mode=ro', uri=True)
    if db.execute('PRAGMA integrity_check').fetchone() != ('ok',):
        sys.exit('the backup is damaged')
    db.execute('SELECT count(*) FROM users')
    db.close()
    for suffix in ('-wal', '-shm'):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)
    os.replace(new, path)
finally:
    if os.path.exists(new):
        os.unlink(new)
