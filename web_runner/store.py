"""Web 版の SQLite を読み書きする。テーブルの定義は web/store.go で管理する"""

import base64
import json
import random
import secrets
import sqlite3
import threading
import time
from dataclasses import dataclass, field
from functools import wraps
from typing import NamedTuple

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

NONCE_SIZE = 12
# 同期のロックの期限。同期中は延ばし続け、異常終了した時だけ期限が切れる
LEASE_SECONDS = 600
# 通知の送信のロックの期限。送信中は延ばし続け、異常終了した時だけ期限が切れて再送できる
SENDING_SECONDS = 150
# 登録済みの予定のキャッシュを使う期間。全員が同時に再取得しないよう、この範囲でばらつかせる
EVENTS_TTL = (18 * 3600, 24 * 3600)
# 更新できない配信の一覧を残す日数。YouTube の規約の30日から、バックアップが残る7日と余裕の1日を引いたもの
STREAMS_DAYS = 22
# 利用を停止されておらず、設定か画面で招待されている人だけを選ぶ条件
ACTIVE = ('NOT blocked AND (allowed(email) OR EXISTS'
          ' (SELECT 1 FROM invites WHERE invites.email = users.email))')


class Stream(NamedTuple):
    """ホームに出す配信。項目の名前は streams テーブルの列と同じ"""
    video_id: str
    title: str
    start_at: int
    live: int
    host: str
    members: str
    channel: str
    ended: int
    started_at: int
    moved_from: int = 0
    canceled: int = 0


class LockLost(Exception):
    """同期のロックの期限が切れ、別のプロセスが同じ人の同期を始めた"""


class Stopped(Exception):
    """同期の途中で、利用の停止、招待の取り消し、削除のどれかがあった"""


def allowed_by(env):
    """設定で許可された人かを判定する関数を返す。web/config.go の Allowed と同じ判定"""
    emails = {email.strip().lower() for email in env.get('ALLOWED_EMAILS', '').split(',')}
    admins = {email.strip().lower() for email in env.get('ADMIN_EMAILS', '').split(',')}
    allowed = (emails | admins) - {'', '*'}
    return lambda email: '*' in emails or email.lower() in allowed


def locked(method):
    """1つの接続を全スレッドで使うため、同時には実行しない"""
    @wraps(method)
    def wrapper(self, *args, **kwargs):
        with self.lock:
            return method(self, *args, **kwargs)
    return wrapper


@dataclass
class Webhook:
    """Discord の送り先"""
    id: int
    url: str = field(repr=False)
    # 送る通知の種類
    kinds: set


@dataclass
class User:
    id: int
    calendar_id: str
    refresh_token: str = field(repr=False)
    webhooks: list
    channel_ids: set
    # 推しを変えた直後は、追加された配信を1件ずつではなくまとめて通知する
    quiet: bool
    # 登録済みの予定のキャッシュ (予定の ID → 内容)。信用できない時は None
    events: dict | None = field(default=None, repr=False)
    events_until: int = 0


class Store:
    def __init__(self, path, encryption_key, allowed):
        # ファイルがない時に空の DB を作らない
        self.db = sqlite3.connect(f'file:{path}?mode=rw', uri=True, timeout=30, isolation_level=None,
                                  check_same_thread=False)
        self.lock = threading.RLock()
        self.owner = secrets.token_hex(16)
        # WAL なので、電源断で直近の結果が失われることはあっても壊れない
        self.db.execute('PRAGMA synchronous = NORMAL')
        self.db.execute('PRAGMA foreign_keys = ON')
        self.db.row_factory = sqlite3.Row
        self.db.create_function('allowed', 1, allowed)
        self.box = AESGCM(base64.b64decode(encryption_key))

    def _open(self, sealed, context):
        return self.box.decrypt(sealed[:NONCE_SIZE], sealed[NONCE_SIZE:], context.encode()).decode()

    @locked
    def oldest_first(self, user_ids):
        """途中で止まっても同じ人が後回しにならないよう、最後の同期が古い順に並べる"""
        synced = {r['id']: r['synced_at'] for r in self.db.execute('SELECT id, synced_at FROM users')}
        return sorted((i for i in user_ids if i in synced), key=synced.get)

    @locked
    def claim(self, user_id):
        """同期のロックを取得する。別のプロセスが同期中なら False を返す"""
        now = int(time.time())
        return self.db.execute(
            'UPDATE users SET locked_until = ?, locked_by = ? WHERE id = ? AND locked_until <= ?',
            (now + LEASE_SECONDS, self.owner, user_id, now)).rowcount == 1

    @locked
    def release(self, user_id):
        # 期限切れの後に別のプロセスが取得したロックは解除しない
        self.db.execute("UPDATE users SET locked_until = 0, locked_by = '' WHERE id = ? AND locked_by = ?",
                        (user_id, self.owner))

    @locked
    def renew(self):
        """このプロセスが同期中の人と、送信中の通知の期限を延ばす"""
        self.db.execute('UPDATE soon_sent SET retry_at = ? WHERE sent_by = ?',
                        (int(time.time()) + SENDING_SECONDS, self.owner))
        self.db.execute('UPDATE users SET locked_until = ? WHERE locked_by = ?',
                        (int(time.time()) + LEASE_SECONDS, self.owner))

    @locked
    def active(self, user_id):
        """今も利用してよい人なら True を返す"""
        row = self.db.execute(f'SELECT 1 FROM users WHERE id = ? AND {ACTIVE}', (user_id,)).fetchone()
        return row is not None

    @locked
    def check_lock(self, user_id):
        """Google に送ってよいかを確かめる"""
        if not self.active(user_id):
            raise Stopped
        row = self.db.execute('SELECT locked_by FROM users WHERE id = ?', (user_id,)).fetchone()
        if not row or row['locked_by'] != self.owner:
            raise LockLost

    @locked
    def forget_events(self, user_id):
        """書き込みの途中で止まった時に古いキャッシュを使わないよう、書き込む前に無効にする"""
        self.db.execute('UPDATE users SET events_until = 0 WHERE id = ?', (user_id,))

    @locked
    def webhook_gone(self, webhook):
        self.db.execute('UPDATE webhooks SET failed = 1 WHERE id = ?', (webhook.id,))

    @locked
    def webhooks(self, user_id):
        """今も送ってよい、1人分の送り先を返す"""
        return self._webhooks('user_id', user_id)

    @locked
    def webhook(self, webhook_id):
        """送り先を返す。解除されたか、送ってはいけなければ None を返す"""
        return next(iter(self._webhooks('webhooks.id', webhook_id)), None)

    def _webhooks(self, column, value):
        return [Webhook(
            id=row['id'],
            url=self._open(row['url'], f'discord_webhook:{row["google_sub"]}'),
            kinds={kind for kind in ('added', 'changed', 'started', 'soon') if row[kind]})
            for row in self.db.execute(f"""
                SELECT webhooks.*, google_sub FROM webhooks JOIN users ON users.id = user_id
                WHERE {column} = ? AND NOT failed AND {ACTIVE} ORDER BY webhooks.id""", (value,))]

    def _favorites(self, user_id):
        return {r['channel_id'] for r in self.db.execute(
            'SELECT channel_id FROM favorites WHERE user_id = ?', (user_id,))}

    @locked
    def user(self, user_id):
        row = self.db.execute(f'SELECT * FROM users WHERE id = ? AND {ACTIVE}', (user_id,)).fetchone()
        if not row or not row['calendar_id']:
            return None
        sub = row['google_sub']
        return User(
            id=row['id'],
            calendar_id=row['calendar_id'],
            refresh_token=self._open(row['refresh_token'], f'refresh_token:{sub}'),
            webhooks=self.webhooks(user_id),
            channel_ids=self._favorites(user_id),
            quiet=bool(row['quiet']),
            events=json.loads(row['events']) if row['events_until'] > time.time() else None,
            events_until=row['events_until'])

    @locked
    def save_result(self, user, status, streams=None, events=None, reread=False):
        """結果を保存する。streams が None なら、前回の配信一覧を残す

        events は登録済みの予定のキャッシュ。None なら、次の同期では Google から再取得する
        """
        until = 0
        if events is not None:
            until = int(time.time()) + random.randint(*EVENTS_TTL) if reread else user.events_until
        self.db.execute('BEGIN IMMEDIATE')
        try:
            # 実行中にカレンダーが作り直されていたら、古い結果で上書きしない
            updated = self.db.execute(
                'UPDATE users SET sync_status = ?, synced_at = ?, events = ?, events_until = ?'
                ' WHERE id = ? AND calendar_id = ? AND locked_by = ?',
                (status, int(time.time()), json.dumps(events or {}, ensure_ascii=False), until,
                 user.id, user.calendar_id, self.owner)).rowcount
            # 実行中に推しが変わっていたら、画面が選び直した一覧を残す。次の同期で正しくなる
            if updated and streams is not None and self._favorites(user.id) == user.channel_ids:
                self.db.execute('UPDATE users SET streams_at = ? WHERE id = ?', (int(time.time()), user.id))
                self.db.execute('DELETE FROM streams WHERE user_id = ?', (user.id,))
                self.db.executemany(
                    f'INSERT INTO streams (user_id, {", ".join(Stream._fields)})'
                    f' VALUES (?{", ?" * len(Stream._fields)})',
                    [(user.id, *stream) for stream in streams])
            self.db.execute('COMMIT')
        except BaseException:
            self.db.execute('ROLLBACK')
            raise

    @locked
    def clear_quiet(self, user):
        # 実行中に推しが変更されていたら、次の同期もまとめて通知する
        if self._favorites(user.id) == user.channel_ids:
            self.db.execute('UPDATE users SET quiet = 0 WHERE id = ? AND locked_by = ?',
                            (user.id, self.owner))

    @locked
    def claim_soon(self, webhook_id, video_id, start_at, text):
        """「もうすぐ開始」をまだ送っていない時だけ True を返す。手動の同期で何度も届くのを防ぐ"""
        now = int(time.time())
        return self.db.execute("""
            INSERT INTO soon_sent (webhook_id, video_id, start_at, retry_at, text, sent_by)
            SELECT id, ?, ?, ?, ?, ? FROM webhooks WHERE id = ? AND soon
            ON CONFLICT DO UPDATE SET retry_at = excluded.retry_at, text = excluded.text,
                sent_by = excluded.sent_by
            WHERE retry_at BETWEEN 1 AND ?""",
            (video_id, start_at, now + SENDING_SECONDS, text, self.owner, webhook_id, now)).rowcount == 1

    @locked
    def claim_unsent(self):
        """送れなかった通知のうち、配信がまだ始まっていないものを、送り先ごとに返す"""
        now = int(time.time())
        unsent = {}
        for row in self.db.execute(f"""
                UPDATE soon_sent SET retry_at = ?, sent_by = ?
                WHERE retry_at BETWEEN 1 AND ? AND start_at > ? AND webhook_id IN (
                    SELECT webhooks.id FROM webhooks JOIN users ON users.id = user_id
                    WHERE {ACTIVE} AND soon AND NOT failed)
                RETURNING webhook_id, video_id, start_at, text""",
                (now + SENDING_SECONDS, self.owner, now, now)).fetchall():
            unsent.setdefault(row['webhook_id'], []).append(
                ('soon', row['text'], (row['video_id'], row['start_at'])))
        return unsent

    @locked
    def finish_soon(self, webhook_id, key, sent):
        """送れたら送信済みにし、送れなければすぐに再送できるようにする"""
        self.db.execute(
            "UPDATE soon_sent SET retry_at = ?, sent_by = '' "
            'WHERE webhook_id = ? AND video_id = ? AND start_at = ? AND sent_by = ?',
            (0 if sent else 1, webhook_id, *key, self.owner))

    @locked
    def clean(self, stats_days):
        now = int(time.time())
        oldest = now - stats_days * 86400
        self.db.execute('DELETE FROM soon_sent WHERE start_at < ?', (now - 86400,))
        self.db.execute('DELETE FROM viewers WHERE at < ?', (oldest,))
        self.db.execute('DELETE FROM subscribers WHERE at < ?', (oldest,))
        self.db.execute('DELETE FROM exact_times WHERE at < ?', (oldest,))
        self.db.execute('DELETE FROM sessions WHERE expires_at <= ?', (now,))
        # 利用を止めた人や、失敗が続く人の分は、同期では入れ替わらない
        self.db.execute('DELETE FROM streams WHERE user_id IN (SELECT id FROM users WHERE streams_at < ?)',
                        (now - STREAMS_DAYS * 86400,))
        self.db.execute("UPDATE users SET events = '{}' WHERE events_until <= ? AND events <> '{}'", (now,))
        # 直近の取得結果にも同じ数が入っている。使うのは1時間までなので、新しく取得しない間も残さない
        self.db.execute("DELETE FROM runner_state WHERE key IN ('snapshot', 'catalog')"
                        " AND json_extract(value, '$.fetched_at') < ?", (now - 86400,))

    @locked
    def save_times(self, at, times, gone=()):
        """YouTube での開始と終了の時刻を記録する

        gone は、YouTube からなくなった動画。同時に動く別のプロセスが、後から古い結果で戻さないように、
        時刻だけを消し、なくなったと確認した時刻を期限まで残す
        """
        self.db.execute('BEGIN IMMEDIATE')
        try:
            self.db.executemany(
                'INSERT INTO exact_times (video_id, started_at, ended_at, at) VALUES (?, ?, ?, ?)'
                ' ON CONFLICT DO UPDATE SET started_at = excluded.started_at,'
                ' ended_at = excluded.ended_at, at = excluded.at WHERE excluded.at > at',
                [(*row, at) for row in times])
            self.db.executemany('UPDATE exact_times SET started_at = 0, ended_at = 0, at = ?1'
                                ' WHERE video_id = ?2 AND at < ?1', [(at, i) for i in gone])
            self.db.execute('COMMIT')
        except BaseException:
            self.db.execute('ROLLBACK')
            raise

    @locked
    def old_times(self, before, limit):
        """before より前に時刻を取得したきりの動画を、古い順に返す"""
        return [r['video_id'] for r in self.db.execute(
            'SELECT video_id FROM exact_times WHERE at < ? AND started_at > 0 ORDER BY at LIMIT ?',
            (before, limit))]

    @locked
    def save_numbers(self, at, viewers, subscribers):
        """視聴中の人数は取得するたびに、登録者数は1日に1件だけ記録する"""
        self.db.execute('BEGIN IMMEDIATE')
        try:
            self.db.executemany(
                'INSERT OR REPLACE INTO viewers (video_id, channel_id, count, at) VALUES (?, ?, ?, ?)',
                [(*row, at) for row in viewers])
            self.db.executemany(
                'INSERT INTO subscribers (channel_id, count, day, at) VALUES (?, ?, ?, ?)'
                ' ON CONFLICT DO UPDATE SET count = excluded.count, at = excluded.at'
                ' WHERE excluded.at > at',
                [(*row, (at + 9 * 3600) // 86400, at) for row in subscribers])
            self.db.execute('COMMIT')
        except BaseException:
            self.db.execute('ROLLBACK')
            raise

    @locked
    def save_history(self, videos, seen_at):
        """全員分の配信を記録する。一覧から消えたものは、最後に見た時のまま残す

        seen_at は一覧を取得した時刻。古い一覧が後から届いても新しい記録を上書きしないよう、
        同じ秒のものも使わない。見送った変化は、次の回で記録する
        """
        self.db.execute('BEGIN IMMEDIATE')
        try:
            self.db.executemany("""
                INSERT INTO history
                    (video_id, host, title, collab, start_at, state, live_at, seen_at, scheduled_at)
                VALUES (?1, ?2, ?3, ?4, ?5, ?6, iif(?6 = 2, ?7, 0), ?7, iif(?6 = 3, ?5, 0))
                ON CONFLICT DO UPDATE SET host = excluded.host, title = excluded.title,
                    collab = excluded.collab, start_at = excluded.start_at, state = excluded.state,
                    scheduled_at = iif(excluded.state = 3, excluded.start_at, scheduled_at),
                    seen_at = excluded.seen_at, live_at = max(live_at, excluded.live_at),
                    ended_at = CASE WHEN excluded.state <> 1 THEN 0
                        WHEN live_at > 0 AND ended_at = 0 THEN ?7 ELSE ended_at END
                WHERE excluded.seen_at > seen_at""",
                [(video_id, host, title, json.dumps(collab, ensure_ascii=False), start_at, state, seen_at)
                 for video_id, host, title, collab, start_at, state in videos])
            self.db.execute('COMMIT')
        except BaseException:
            self.db.execute('ROLLBACK')
            raise

    @locked
    def tracked_video_ids(self):
        """全員の画面に出ている配信を返す"""
        return [r['video_id'] for r in self.db.execute('SELECT DISTINCT video_id FROM streams')]

    @locked
    def saved_streams(self, user_id):
        """前回の同期で保存した配信一覧を返す"""
        return [Stream(*r) for r in self.db.execute(
            f'SELECT {", ".join(Stream._fields)} FROM streams WHERE user_id = ?', (user_id,))]

    @locked
    def state(self, key):
        row = self.db.execute('SELECT value FROM runner_state WHERE key = ?', (key,)).fetchone()
        return json.loads(row['value']) if row else {}

    @locked
    def save_state(self, key, value):
        self.db.execute('INSERT INTO runner_state (key, value) VALUES (?, ?) '
                        'ON CONFLICT (key) DO UPDATE SET value = excluded.value', (key, json.dumps(value)))

    @locked
    def spend(self, day, units):
        """消費量を足す。手動と定期の同期が同時に足しても、どちらも数える"""
        self.db.execute("""
            INSERT INTO runner_state (key, value) VALUES ('quota', json_object('day', ?1, 'units', ?2))
            ON CONFLICT (key) DO UPDATE SET value = json_object('day', ?1, 'units', ?2 +
                iif(json_extract(value, '$.day') = ?1, json_extract(value, '$.units'), 0))""", (day, units))
