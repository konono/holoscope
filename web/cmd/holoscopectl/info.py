import os
import sqlite3

db = sqlite3.connect(f"file:{os.environ['DATABASE_PATH']}?mode=rw", uri=True, timeout=30)
users = db.execute('SELECT count(*) FROM users').fetchone()[0]
tables = {name for name, in db.execute("SELECT name FROM sqlite_master WHERE type = 'table'")}
history = db.execute('SELECT count(*) FROM history').fetchone()[0] if 'history' in tables else 0
print(f'データ:   利用者 {users} 人、配信の記録 {history} 件')
