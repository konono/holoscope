"""Web 版の SQLite を読み書きする。テーブルの定義は web/store.go で管理する"""

import base64
import json
import sqlite3
import time
from dataclasses import dataclass, field

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

NONCE_SIZE = 12


@dataclass
class User:
    id: int
    calendar_id: str
    refresh_token: str = field(repr=False)
    webhook_url: str | None = field(repr=False)
    channel_ids: set
    notify: dict
    # 推しを変えた直後は、追加された配信を1件ずつではなくまとめて通知する
    quiet: bool


class Store:
    def __init__(self, path, encryption_key):
        # ファイルがない時に空の DB を作らない
        self.db = sqlite3.connect(f'file:{path}?mode=rw', uri=True, timeout=10, isolation_level=None)
        self.db.execute('PRAGMA foreign_keys = ON')
        self.db.row_factory = sqlite3.Row
        self.box = AESGCM(base64.b64decode(encryption_key))

    def _open(self, sealed, context):
        return self.box.decrypt(sealed[:NONCE_SIZE], sealed[NONCE_SIZE:], context.encode()).decode()

    def user(self, user_id):
        row = self.db.execute('SELECT * FROM users WHERE id = ?', (user_id,)).fetchone()
        if not row or not row['calendar_id']:
            return None
        sub = row['google_sub']
        webhook = row['discord_webhook']
        return User(
            id=row['id'],
            calendar_id=row['calendar_id'],
            refresh_token=self._open(row['refresh_token'], f'refresh_token:{sub}'),
            webhook_url=self._open(webhook, f'discord_webhook:{sub}') if webhook else None,
            channel_ids={r['channel_id'] for r in self.db.execute(
                'SELECT channel_id FROM favorites WHERE user_id = ?', (user_id,))},
            notify={kind: bool(row[f'notify_{kind}']) for kind in ('added', 'changed', 'started', 'soon')},
            quiet=bool(row['quiet']))

    def save_result(self, user, status, streams=None):
        """結果を保存する。streams が None なら、前回の配信一覧を残す"""
        self.db.execute('BEGIN IMMEDIATE')
        try:
            # 実行中にカレンダーが作り直されていたら、古い結果で上書きしない
            updated = self.db.execute(
                'UPDATE users SET sync_status = ?, synced_at = ? WHERE id = ? AND calendar_id = ?',
                (status, int(time.time()), user.id, user.calendar_id)).rowcount
            if updated and streams is not None:
                self.db.execute('DELETE FROM streams WHERE user_id = ?', (user.id,))
                self.db.executemany(
                    'INSERT INTO streams (user_id, video_id, title, start_at, live) VALUES (?, ?, ?, ?, ?)',
                    [(user.id, *stream) for stream in streams])
            self.db.execute('COMMIT')
        except BaseException:
            self.db.execute('ROLLBACK')
            raise

    def clear_quiet(self, user):
        # 実行中に推しが変更されていたら、次の同期もまとめて通知する
        current = {r['channel_id'] for r in self.db.execute(
            'SELECT channel_id FROM favorites WHERE user_id = ?', (user.id,))}
        if current == user.channel_ids:
            self.db.execute('UPDATE users SET quiet = 0 WHERE id = ?', (user.id,))

    def claim_soon(self, user_id, video_id, start_at):
        """「もうすぐ開始」を初めて送る時だけ True を返す。手動の同期で何度も届くのを防ぐ"""
        self.db.execute('DELETE FROM soon_sent WHERE start_at < ?', (int(time.time()) - 86400,))
        return self.db.execute(
            'INSERT OR IGNORE INTO soon_sent (user_id, video_id, start_at) VALUES (?, ?, ?)',
            (user_id, video_id, start_at)).rowcount == 1

    def tracked_video_ids(self):
        """全員の画面に出ている、配信中とこれからの配信を返す"""
        return [r['video_id'] for r in self.db.execute('SELECT DISTINCT video_id FROM streams')]

    def state(self, key):
        row = self.db.execute('SELECT value FROM runner_state WHERE key = ?', (key,)).fetchone()
        return json.loads(row['value']) if row else {}

    def save_state(self, key, value):
        self.db.execute('INSERT INTO runner_state (key, value) VALUES (?, ?) '
                        'ON CONFLICT (key) DO UPDATE SET value = excluded.value', (key, json.dumps(value)))
