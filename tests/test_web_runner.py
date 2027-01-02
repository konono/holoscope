import base64
import json
import pathlib
import re
import sqlite3
import time
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import arrow
import pytest
import requests
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from google.auth.exceptions import RefreshError
from googleapiclient.errors import HttpError

from holoscope.core import Holoscope
from holoscope.datamodel import DiscordConfiguration, YoutubeConfiguration
from holoscope.members import load_members
from web_runner import __main__ as runner
from web_runner import history, source, sync
from web_runner.store import Store

ROOT = pathlib.Path(__file__).parent.parent
KEY = bytes(32)
MEMBERS = load_members()
OKAYU, SUBARU, KORONE = (MEMBERS[n] for n in ('猫又おかゆ', '大空スバル', '戌神ころね'))
GONE = MEMBERS['潤羽るしあ']


def seal(value, context):
    return bytes(12) + AESGCM(KEY).encrypt(bytes(12), value.encode(), context.encode())


def video(video_id, channel_id, start=None, title='T', **times):
    start = start or arrow.utcnow().shift(hours=5).floor('second')
    return {'id': video_id,
            'snippet': {'title': title, 'channelId': channel_id, 'channelTitle': f'Ch-{channel_id[-3:]}',
                        'liveBroadcastContent': 'upcoming'},
            'liveStreamingDetails': {'scheduledStartTime': start.isoformat(), **times}}


class FakeYoutube:
    def __init__(self, videos):
        self.data = {v['id']: v for v in videos}
        self.calls = []
        self.subscribers = {}

    def _list(self, kind, items, ids):
        ids = ids.split(',')
        assert len(ids) <= 50
        self.calls.append((kind, len(ids)))
        return SimpleNamespace(execute=lambda: {'items': [items[i] for i in ids if i in items]})

    def videos(self):
        return SimpleNamespace(list=lambda id, part: self._list('videos', self.data, id))

    def channels(self):
        channels = {c: {'id': c, 'snippet': {'customUrl': f'@handle{n}'},
                        'statistics': self.subscribers.get(c, {})}
                    for n, c in enumerate(MEMBERS.values()) if c != GONE}
        return SimpleNamespace(list=lambda id, part: self._list('channels', channels, id))


class FakeCalendar:
    """events().insert / update / delete / list だけを再現する"""

    def __init__(self, missing=False, fail_insert=False):
        self.items, self.log, self.missing, self.fail_insert = {}, [], missing, fail_insert

    def events(self):
        return self

    def _do(self, name, action, fail=False):
        def execute():
            if fail:
                raise HttpError(SimpleNamespace(status=404 if name == 'list' else 403, reason='x'), b'{}')
            if name != 'list':
                self.log.append(name)
            return action()
        return SimpleNamespace(execute=execute)

    def list(self, **_):
        items = [{'id': k, **v} for k, v in self.items.items()]
        return self._do('list', lambda: {'items': items}, self.missing)

    def insert(self, calendarId, body):
        def action():
            event_id = f'e{len(self.log)}'
            self.items[event_id] = body
            return {'id': event_id, **body}
        return self._do('insert', action, self.fail_insert)

    def update(self, calendarId, eventId, body):
        return self._do('update', lambda: self.items.update({eventId: body}) or {'id': eventId, **body})

    def delete(self, calendarId, eventId):
        return self._do('delete', lambda: self.items.pop(eventId))

    def titles(self):
        return sorted(body['summary'] for body in self.items.values())


class World:
    def __init__(self, path):
        self.path = path
        self.db = sqlite3.connect(path, isolation_level=None)
        # 本番と同じ定義を使うため、Go のコードからマイグレーションを取り出す
        source = (ROOT / 'web/store.go').read_text()
        for sql in re.findall(r'`([^`]+)`', source.split('var migrations')[1].split('\n}\n')[0]):
            self.db.executescript(sql)
        self.videos, self.calendars, self.sent = [], {}, []
        self.holodule = None
        self.schedule = []
        self.subscribers = {}
        self.env = {}
        self.youtube = None
        self.disconnected = set()

    def add_user(self, user_id, *channels, quiet=0, webhook=True):
        sub = f'sub{user_id}'
        self.db.execute(
            'INSERT INTO users (id, google_sub, email, refresh_token, calendar_id, created_at,'
            ' quiet) VALUES (?, ?, ?, ?, ?, 0, ?)',
            (user_id, sub, 'x@example.com', seal(sub, f'refresh_token:{sub}'), f'cal{user_id}',
             quiet))
        if webhook:
            self.add_webhook(user_id, user_id)
        self.choose(user_id, *channels)
        self.calendars[sub] = FakeCalendar()
        return self.calendars[sub]

    def add_webhook(self, user_id, name, *kinds):
        """kinds を渡せば、その種類だけを送る"""
        on = [int(not kinds or kind in kinds) for kind in ('added', 'changed', 'started', 'soon')]
        url = seal(f'https://discord.example/{name}', f'discord_webhook:sub{user_id}')
        self.db.execute('INSERT INTO webhooks (user_id, name, url, added, changed, started, soon)'
                        ' VALUES (?, ?, ?, ?, ?, ?, ?)', (user_id, str(name), url, *on))

    def choose(self, user_id, *channels):
        self.db.execute('DELETE FROM favorites WHERE user_id = ?', (user_id,))
        self.db.executemany('INSERT INTO favorites (user_id, channel_id) VALUES (?, ?)',
                            [(user_id, c) for c in channels])

    def state(self, key):
        row = self.db.execute('SELECT value FROM runner_state WHERE key = ?', (key,)).fetchone()
        return json.loads(row[0])

    def age_snapshot(self, seconds):
        self.db.execute("UPDATE runner_state SET value = json_set(value, '$.fetched_at', ?)"
                        " WHERE key = 'snapshot'", (time.time() - seconds,))

    def status(self, user_id):
        return self.db.execute('SELECT sync_status FROM users WHERE id = ?', (user_id,)).fetchone()[0]

    def _connect(self, refresh_token, *_):
        if refresh_token in self.disconnected:
            raise sync.Disconnected
        return self.calendars[refresh_token]

    def _get(self, url, **_):
        if url == history.URL:
            if isinstance(self.schedule, Exception):
                raise self.schedule
            body = {'dateGroupList': [{'videoList': self.schedule}]}
            return SimpleNamespace(json=lambda: body, raise_for_status=lambda: None)
        if isinstance(self.holodule, Exception):
            raise self.holodule
        ids = self.holodule if self.holodule is not None else [v['id'] for v in self.videos]
        return SimpleNamespace(text=''.join(f'https://www.youtube.com/watch?v={i} ' for i in ids),
                               raise_for_status=lambda: None)

    def _post(self, url, json, **_):
        for message in json['content'].split('\n\n'):
            self.sent.append((url.rsplit('/', 1)[1], message.split('\n')[0]))
        return SimpleNamespace(ok=True)

    def run(self, *user_ids, fresh=True, resend=None):
        self.sent.clear()
        self.youtube = FakeYoutube(self.videos)
        self.youtube.subscribers = self.subscribers
        env = {**self.env, 'DATABASE_PATH': str(self.path),
               'ENCRYPTION_KEY': base64.b64encode(KEY).decode(),
               'YOUTUBE_API_KEY': 'k', 'GOOGLE_CLIENT_ID': 'i', 'GOOGLE_CLIENT_SECRET': 's',
               'ALERT_WEBHOOK_URL': 'https://discord.example/admin', 'ALLOWED_EMAILS': 'X@example.com'}
        with patch.object(runner, 'build', return_value=self.youtube), \
                patch.object(runner, 'build_calendar', self._connect), \
                patch('requests.get', self._get), patch('requests.post', self._post):
            if user_ids or resend is False:
                runner.run(list(user_ids), env, fresh)
            else:
                runner.resend(env)
        return [text for _, text in self.sent]


def vid(n):
    return f'video{n:06d}'


def test_matches_the_lambda_version(world, config):
    """同じ推しなら、カレンダーの内容と通知が Lambda 版と同じになる"""
    now = arrow.utcnow().floor('second')
    steps = [
        [video(vid(1), OKAYU), video(vid(2), SUBARU, title='@handle999 ' + OKAYU), video(vid(3), KORONE)],
        [video(vid(1), OKAYU, now.shift(hours=6)), video(vid(2), SUBARU, title=OKAYU),
         video(vid(4), OKAYU, now.shift(minutes=10))],
        [video(vid(1), OKAYU, now.shift(hours=6), actualStartTime=now.isoformat())],
        [video(vid(1), OKAYU, now.shift(hours=6), actualStartTime=now.isoformat(),
               actualEndTime=now.shift(hours=3).isoformat()), video(vid(5), OKAYU)],
    ]
    config.holodule.holomenbers = ['猫又おかゆ']
    config.youtube = YoutubeConfiguration(api_key='k')
    config.discord = DiscordConfiguration(webhook_url='https://discord.example/1')
    web, original = world.add_user(1, OKAYU), FakeCalendar()
    for videos in steps:
        world.videos = videos
        sent = world.run(1)
        world.sent.clear()
        with patch('holoscope.core.build', return_value=FakeYoutube(videos)), \
                patch('holoscope.utils.TokenManager'), \
                patch('holoscope.utils.build', return_value=original), \
                patch('requests.get', world._get), patch('requests.post', world._post):
            Holoscope(config).run()
        assert sent and sent == [text for _, text in world.sent]
        assert web.items == original.items
        assert web.log == original.log
    assert world.status(1) == 'ok'


def test_headings_match_the_exporter():
    source = (ROOT / 'holoscope/exporter_plugin/google_calendar.py').read_text()
    assert set(re.findall(r"self\._notify\('(.+?)'", source)) == set(sync.KINDS)


def test_users_are_independent_and_share_requests(world):
    world.videos = [video(vid(n), OKAYU if n % 2 else SUBARU) for n in range(60)]
    first = world.add_user(1, OKAYU)
    world.add_user(2, OKAYU)
    world.add_user(3, OKAYU)
    world.add_user(4, OKAYU)
    last = world.add_user(5, SUBARU)
    world.disconnected.add('sub2')
    world.calendars['sub3'].missing = True
    world.calendars['sub4'].events = MagicMock(side_effect=ValueError('secret'))
    world.run(1, 2, 3, 4, 5)
    statuses = [world.status(n) for n in range(1, 6)]
    assert statuses == ['ok', 'disconnected', 'calendar_missing', 'error', 'ok']
    assert len(first.items) == len(last.items) == 30
    assert sorted(world.youtube.calls) == [
        ('channels', 41), ('channels', 50), ('videos', 10), ('videos', 50)]
    assert {to for to, _ in world.sent} == {'1', '5'}


def test_errors_are_logged_without_their_message(world, caplog):
    world.add_user(1, OKAYU).events = MagicMock(side_effect=ValueError('secret'))
    world.run(1)
    assert 'ValueError' in caplog.text and 'secret' not in caplog.text


def test_notification_types_can_be_turned_off(world):
    world.add_user(1, OKAYU)
    world.db.execute('UPDATE webhooks SET added = 0')
    world.videos = [video(vid(1), OKAYU)]
    assert world.run(1) == []
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(hours=7).floor('second'))]
    assert world.run(1) == ['【通知】配信開始時刻が変更されました']


def test_each_destination_gets_its_own_types(world):
    world.add_user(1, OKAYU, quiet=1)
    world.add_webhook(1, 'friends', 'changed', 'soon')
    world.add_webhook(1, 'off', 'added')
    world.db.execute("UPDATE webhooks SET added = 0 WHERE name = 'off'")
    world.videos = [video(vid(1), OKAYU), video(vid(2), OKAYU)]
    world.run(1)
    assert world.sent == [('1', '【通知】推しの配信を2件、カレンダーに追加しました')]
    # どの送り先にも1回ずつ届き、予定は1回しか書き換えない
    world.videos[0] = video(vid(1), OKAYU, arrow.utcnow().shift(minutes=10).floor('second'))
    world.run(1)
    assert sorted({to for to, _ in world.sent}) == ['1', 'friends']
    assert len(world.sent) == 4 and len(world.calendars['sub1'].items) == 2
    world.run(1)
    assert world.sent == []


def test_new_favorites_are_announced_once_as_a_summary(world):
    world.add_user(1, OKAYU, quiet=1)
    world.videos = [video(vid(1), OKAYU), video(vid(2), OKAYU)]
    assert world.run(1) == ['【通知】推しの配信を2件、カレンダーに追加しました']
    world.videos.append(video(vid(3), OKAYU))
    assert world.run(1) == ['【通知】新しい配信が追加されました']


def test_soon_is_sent_once_even_if_synced_again(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(minutes=10).floor('second'))]
    world.run(1)
    assert world.run(1) == ['【通知】配信がもうすぐ開始されます！']
    assert world.run(1) == []


def test_removed_favorite_is_removed_from_the_calendar(world):
    past = arrow.utcnow().shift(hours=-3).floor('second')
    calendar = world.add_user(1, OKAYU, SUBARU)
    world.videos = [video(vid(1), OKAYU, title='okayu'), video(vid(2), SUBARU, title='subaru'),
                    video(vid(3), SUBARU, arrow.utcnow().shift(hours=9), title=f'collab {OKAYU}'),
                    video(vid(4), SUBARU, past, title='past', actualStartTime=past.isoformat())]
    world.run(1)
    assert len(calendar.items) == 4
    world.choose(1, OKAYU)
    world.run(1)
    assert {t.split(': ')[1].split()[0] for t in calendar.titles()} == {'past', 'okayu', 'collab'}
    world.choose(1)
    world.run(1)
    assert len(calendar.items) == 1 and world.status(1) == 'ok'


def test_retired_member_does_not_stop_the_others(world):
    calendar = world.add_user(1, OKAYU, GONE)
    world.videos = [video(vid(1), OKAYU)]
    world.run(1)
    assert world.status(1) == 'ok' and len(calendar.items) == 1


def test_streams_are_saved_for_the_home_page(world):
    now = arrow.utcnow().floor('second')
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, now.shift(hours=2)),
                    video(vid(2), OKAYU, now.shift(hours=-1), actualStartTime=now.isoformat()),
                    video(vid(3), OKAYU, now.shift(hours=-5),
                          actualStartTime=now.shift(hours=-5).isoformat(), actualEndTime=now.isoformat())]
    world.run(1)
    rows = world.db.execute('SELECT video_id, live, ended, started_at FROM streams ORDER BY video_id')
    assert rows.fetchall() == [
        (vid(1), 0, 0, 0), (vid(2), 1, 0, now.int_timestamp),
        (vid(3), 0, 1, now.shift(hours=-5).int_timestamp)]


def test_late_streams_stay_on_the_home_page(world):
    """予定の時刻に始まっていない自枠とコラボも残す。何日も始まらない枠は外す"""
    now = arrow.utcnow().floor('second')
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, now.shift(minutes=-20)),
                    video(vid(2), SUBARU, now.shift(seconds=-3), title=f'with {OKAYU}'),
                    video(vid(3), OKAYU, now.shift(days=-3))]
    world.run(1)
    rows = world.db.execute('SELECT video_id, live, ended FROM streams ORDER BY video_id')
    assert rows.fetchall() == [(vid(1), 0, 0), (vid(2), 0, 0)]


def test_changes_before_the_start_are_remembered(world):
    """開始予定の変更と、枠がなくなったことを、次の同期からも画面に出せるように残す"""
    now = arrow.utcnow().floor('second')
    first, second, third = (now.shift(hours=n) for n in (2, 3, 4))
    world.add_user(1, OKAYU)

    def sync_with(*videos):
        world.videos = list(videos)
        world.run(1)
        return world.db.execute('SELECT video_id, start_at, moved_from, canceled FROM streams'
                                ' ORDER BY video_id').fetchall()
    other = video(vid(2), SUBARU, title=f'with {OKAYU}')
    kept = (vid(2), arrow.get(other['liveStreamingDetails']['scheduledStartTime']).int_timestamp, 0, 0)
    a, b, c = (t.int_timestamp for t in (first, second, third))
    assert sync_with(video(vid(1), OKAYU, first), other) == [(vid(1), a, 0, 0), kept]
    assert sync_with(video(vid(1), OKAYU, second), other) == [(vid(1), b, a, 0), kept]
    assert sync_with(video(vid(1), OKAYU, second), other) == [(vid(1), b, a, 0), kept]
    assert sync_with(video(vid(1), OKAYU, third), other) == [(vid(1), c, b, 0), kept]
    for _ in range(2):
        assert sync_with(other) == [(vid(1), c, b, 1), kept]
    # 枠が戻れば、予定に戻す
    assert sync_with(video(vid(1), OKAYU, third), other) == [(vid(1), c, b, 0), kept]
    # タイトルから推しの名前がなくなっただけなら、中止ではない
    other['snippet']['title'] = 'T'
    assert sync_with(video(vid(1), OKAYU, third), other) == [(vid(1), c, b, 0)]
    # 取得を止めていて分からない時は、中止とみなさない
    world.db.execute("UPDATE runner_state SET value = json_set(value, '$.units', 9000) WHERE key = 'quota'")
    world.age_snapshot(600)
    world.choose(1, OKAYU, SUBARU)
    world.videos = []
    world.run(1, fresh=False)
    assert world.db.execute('SELECT count(*) FROM streams WHERE canceled').fetchone() == (0,)


def test_end_time_is_corrected_after_the_stream(world):
    now = arrow.utcnow().floor('second')
    start, end = now.shift(hours=-4), now.shift(minutes=-5)
    calendar = world.add_user(1, OKAYU)
    began = video(vid(1), OKAYU, start, actualStartTime=start.isoformat())
    finished = video(vid(1), OKAYU, start, actualStartTime=start.isoformat(), actualEndTime=end.isoformat())

    def period():
        event, = calendar.items.values()
        return tuple(arrow.get(event[key]['dateTime']) for key in ('start', 'end'))
    world.videos = [began, video(vid(2), SUBARU)]
    world.run(1)
    assert period() == (start, start.shift(hours=1))

    world.videos[0] = finished
    assert world.run(1) == [] and period() == (start, end)
    log = list(calendar.log)
    world.holodule = [vid(2)]  # 一覧から消えても、書き換えず、ホームにも残す
    world.run(1)
    assert calendar.log == log and period() == (start, end)
    assert world.db.execute('SELECT video_id, ended FROM streams').fetchall() == [(vid(1), 1)]


def test_past_streams_outlive_the_holodule(world):
    now = arrow.utcnow().floor('second')
    calendar = world.add_user(1, OKAYU)

    def ended(video_id, **ago):
        start = now.shift(**ago)
        return video(video_id, OKAYU, start, actualStartTime=start.isoformat(),
                     actualEndTime=start.shift(minutes=30).isoformat())

    def shown():
        return [r[0] for r in world.db.execute('SELECT video_id FROM streams ORDER BY video_id')]
    world.videos = [ended(vid(1), hours=-1), ended(vid(2), hours=-2), ended(vid(3), days=-3),
                    video(vid(4), SUBARU)]
    world.run(1)
    log = list(calendar.log)
    del world.videos[1]  # 非公開か削除
    with patch('holoscope.uploads.find_video_ids', return_value=[]):
        for holodule in ([vid(4)], requests.ConnectionError()):
            world.holodule = holodule
            world.run(1)
            assert shown() == [vid(1)] and calendar.log == log
        world.choose(1, SUBARU)
        world.run(1)
        assert vid(1) not in shown()


def test_streams_remember_who_appears(world):
    world.add_user(1, OKAYU, KORONE)
    later = arrow.utcnow().shift(hours=8).floor('second')
    world.videos = [video(vid(1), OKAYU), video(vid(2), SUBARU, later, title=f'with {OKAYU} {KORONE}')]
    world.run(1)
    rows = world.db.execute('SELECT host, members, channel, title FROM streams ORDER BY video_id')
    assert [(host, set(members.split()), *names) for host, members, *names in rows] == [
        (OKAYU, {OKAYU}, f'Ch-{OKAYU[-3:]}', 'T'),
        (SUBARU, {OKAYU, KORONE}, f'Ch-{SUBARU[-3:]}', f'with {OKAYU} {KORONE}')]


def test_everyones_streams_are_kept_to_choose_again(world):
    """推しでないメンバーの配信も残し、推しを変えた時に画面がすぐに選び直せるようにする"""
    world.add_user(1, OKAYU)
    now = arrow.utcnow().floor('second')
    world.videos = [
        video(vid(1), SUBARU, title=f'with {KORONE}'), video(vid(2), 'UCother', title=KORONE),
        video(vid(3), 'UCother'), video(vid(4), OKAYU, now.shift(hours=-1)),
        video(vid(5), OKAYU, now.shift(hours=-1), actualStartTime=now.isoformat()),
        video(vid(6), OKAYU, actualStartTime=now.isoformat(), actualEndTime=now.isoformat())]
    world.run(1)
    catalog = world.state('catalog')
    assert time.time() - catalog['fetched_at'] < 60
    keys = ('id', 'host', 'mentions', 'live', 'ended')
    assert [tuple(s[k] for k in keys) for s in catalog['streams']] == [
        (vid(1), SUBARU, [KORONE], False, False), (vid(2), 'UCother', [KORONE], False, False),
        (vid(4), OKAYU, [], False, False), (vid(5), OKAYU, [], True, False),
        (vid(6), OKAYU, [], False, True)]


def test_favorites_changed_during_a_sync_keep_their_streams(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]

    def home_streams(*_):
        world.choose(1, SUBARU)
        return [('old', 'T', 1, 0, '', '', '', 0, 0)]
    with patch.object(sync, 'home_streams', home_streams):
        world.run(1)
    assert world.db.execute('SELECT count(*) FROM streams').fetchone()[0] == 0


def test_failed_writes_are_reported(world):
    world.add_user(1, OKAYU).fail_insert = True
    world.videos = [video(vid(1), OKAYU)]
    world.run(1)
    assert world.status(1) == 'partial'


def test_holodule_failure_alerts_the_operator_once(world):
    calendar = world.add_user(1, OKAYU, webhook=False)
    world.add_user(2, OKAYU, webhook=False)
    world.holodule = requests.ConnectionError()
    world.videos = [video(vid(1), OKAYU)]
    with patch('holoscope.uploads.find_video_ids', return_value=[vid(1)]) as search:
        world.run(1, 2)
        assert search.call_count == 1
        assert [to for to, _ in world.sent] == ['admin']
        assert world.run(1, 2) == [] and search.call_count == 1
    assert len(calendar.items) == 1 and world.status(1) == 'partial'
    world.holodule = None
    assert '復旧' in world.run(1)[0]
    assert world.state('health')['healthy']


def test_users_without_a_calendar_are_skipped(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    world.db.execute("UPDATE users SET calendar_id = ''")
    world.run(1, 99)
    assert world.status(1) == ''


def test_refresh_errors():
    cases = {'invalid_grant: revoked': sync.Disconnected, 'server error': RefreshError}
    for message, expected in cases.items():
        with patch.object(sync.Credentials, 'refresh', side_effect=RefreshError(message)):
            with pytest.raises(expected):
                sync.build_calendar('r', 'i', 's', None, None)


def test_missing_database_is_not_created(tmp_path):
    with pytest.raises(sqlite3.OperationalError):
        Store(tmp_path / 'none.db', base64.b64encode(KEY), lambda email: True)
    assert not list(tmp_path.iterdir())


def test_manual_sync_reuses_recent_results(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU), video(vid(2), SUBARU)]
    world.run(1)
    used = world.state('quota')['units']
    assert used == 3  # チャンネル2回、動画1回

    # 推しを変えても、保存した結果からすぐに反映できる
    world.choose(1, OKAYU, SUBARU)
    with patch.object(world, '_get', side_effect=AssertionError):
        for _ in range(20):
            world.run(1, fresh=False)
            assert world.youtube.calls == []
    assert len(calendar.items) == 2 and world.state('quota')['units'] == used

    world.age_snapshot(source.REUSE_SECONDS + 1)
    world.run(1, fresh=False)
    assert len(world.youtube.calls) == 3
    world.run(1)
    assert len(world.youtube.calls) == 3  # 自動の同期は必ず再取得する


def test_reusing_results_does_not_extend_their_life(world):
    world.add_user(1, OKAYU)
    world.add_user(2, OKAYU)
    world.videos = [video(vid(1), OKAYU), video(vid(2), OKAYU)]
    world.run(1)
    world.age_snapshot(200)
    before = world.state('snapshot')['fetched_at']
    # 2人目だけが追跡している、ホロジュールにない配信を追加で取得する
    world.videos.append(video(vid(3), OKAYU))
    world.db.execute("INSERT INTO streams (user_id, video_id, title, start_at, live)"
                     " VALUES (2, ?, 'T', 1, 0)",
                     (vid(3),))
    world.run(2, fresh=False)
    assert world.youtube.calls == [('videos', 1)]
    assert vid(3) in world.state('snapshot')['videos'] and world.state('snapshot')['fetched_at'] == before


def test_manual_sync_stops_fetching_near_the_limit(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU), video(vid(2), SUBARU)]
    world.run(1)
    quota = {**world.state('quota'), 'units': source.MANUAL_LIMIT}
    world.db.execute("UPDATE runner_state SET value = ? WHERE key = 'quota'", (json.dumps(quota),))
    world.age_snapshot(20 * 60)
    world.choose(1, SUBARU)
    world.run(1, fresh=False)
    assert world.youtube.calls == [] and world.status(1) == 'ok'
    actors = [body['extendedProperties']['private']['actor'] for body in calendar.items.values()]
    assert actors == ['大空スバル']

    world.age_snapshot(source.STALE_SECONDS + 1)
    with pytest.raises(source.LimitReached):
        world.run(1, fresh=False)
    world.run(1)
    assert world.youtube.calls  # 自動の同期は続ける
    quota['day'] = '2000-01-01'
    world.db.execute("UPDATE runner_state SET value = ? WHERE key = 'quota'", (json.dumps(quota),))
    world.run(1)
    assert world.state('quota')['units'] == 3  # 日付が変わると0から数える


def test_fallback_results_are_reused(world):
    first, second = world.add_user(1, OKAYU), world.add_user(2, OKAYU)
    world.holodule = requests.ConnectionError()
    world.videos = [video(vid(1), OKAYU)]
    with patch('holoscope.uploads.find_video_ids', return_value=[vid(1)]) as search:
        world.run(1)
        world.run(2, fresh=False)
        assert search.call_count == 1
    assert len(first.items) == len(second.items) == 1
    assert world.state('quota')['units'] == 2 + len(MEMBERS) + 1


def test_youtube_failure_is_not_repeated_for_every_user(world):
    for n in range(1, 6):
        world.add_user(n, OKAYU)
    error = HttpError(SimpleNamespace(status=403, reason='x'), b'')
    with patch.object(FakeYoutube, 'channels', side_effect=error) as api:
        world.run(1, 2, 3, 4, 5)
    assert api.call_count == 1 and {world.status(n) for n in range(1, 6)} == {'error'}


def listed(n, status, at='2027/01/01 20:00:05', host='猫又おかゆ', collab=()):
    return {'url': f'https://www.youtube.com/watch?v={vid(n)}', 'name': host, 'title': ' 歌枠 ',
            'collaboTalents': [{'name': name} for name in collab], 'datetime': at, 'status': status}


def test_every_broadcast_is_recorded(world, caplog):
    def rows():
        return [tuple(r) for r in world.db.execute(
            'SELECT video_id, host, title, collab, start_at, state, live_at, ended_at FROM history'
            ' ORDER BY video_id')]

    def run(now, *schedule, **kwargs):
        world.schedule = list(schedule)
        with patch('web_runner.store.time.time', return_value=now):
            world.run(1, **kwargs)
        return rows()

    world.add_user(1, SUBARU)
    world.videos = [video(vid(1), OKAYU)]
    planned = int(arrow.get('2027-01-01T20:00:00+09:00').timestamp())
    now = int(time.time())
    first = (vid(1), '猫又おかゆ', '歌枠', '["Risu"]')
    other = {**listed(9, 1), 'url': 'https://www.twitch.tv/x'}
    assert run(now, listed(1, 3, '2027/01/01 20:00:00', collab=['Risu']), listed(2, 1), other) == [
        (*first, planned, 3, 0, 0), (vid(2), '猫又おかゆ', '歌枠', '[]', planned + 5, 1, 0, 0)]
    # 始まると実際の時刻になり、配信中と終了を確認した時刻が残る。手動の同期では記録しない
    live = listed(1, 2, collab=['Risu'])
    assert run(now + 900, live)[0] == (*first, planned + 5, 2, now + 900, 0)
    assert run(now + 1000, listed(1, 1), fresh=False)[0][5] == 2
    assert run(now + 1800, live)[0][6:] == (now + 1800, 0)
    done = listed(1, 1, collab=['Risu'])
    assert run(now + 2700, done)[0] == (*first, planned + 5, 1, now + 1800, now + 2700)
    saved = run(now + 3600, done)
    assert saved[0][6:] == (now + 1800, now + 2700)
    # 一覧から消えても、取得や解析に失敗しても、記録は残り、同期も続く
    assert run(now + 4500) == saved
    world.schedule = requests.ConnectionError('secret')
    world.run(1)
    assert run(now + 5400, listed(3, 1), {'url': done['url']}) == saved
    assert world.status(1) == 'ok'
    assert 'could not record' in caplog.text and 'secret' not in caplog.text


def test_everything_is_collected_without_users(world):
    def everything():
        rows = {t: sorted(map(tuple, world.db.execute(f'SELECT {c} FROM {t}'))) for t, c in {
            'viewers': 'video_id, count', 'subscribers': 'channel_id, count',
            'exact_times': 'video_id, started_at, ended_at', 'history': 'video_id, state'}.items()}
        for table in rows:
            world.db.execute(f'DELETE FROM {table}')
        return rows, world.state('catalog')['streams'], world.state('quota')['units']

    began = arrow.utcnow().shift(hours=-1).floor('second').isoformat()
    world.schedule = [listed(1, 1)]
    world.videos = [video(vid(1), OKAYU, actualStartTime=began, concurrentViewers='1234'),
                    video(vid(2), SUBARU)]
    world.subscribers = {OKAYU: {'subscriberCount': '2000000'}}
    world.run()
    assert not world.db.execute('SELECT * FROM history').fetchall()  # 通知の再送では記録しない
    world.run(resend=False)
    rows, streams, units = everything()
    assert all(rows.values()) and len(streams) == 2
    # 利用者がいる時と同じものを、同じ消費量で取得する
    for favorites in ((), (OKAYU,)):
        world.db.execute("DELETE FROM runner_state WHERE key = 'quota'")
        world.add_user(1, *favorites)
        world.run(1)
        assert everything() == (rows, streams, units)
        world.db.execute('DELETE FROM users')
    world.holodule = requests.ConnectionError()
    with patch('holoscope.uploads.find_video_ids', return_value=[vid(1)]):
        assert world.run(resend=False)  # 運営者に知らせて、代わりの方法で取得する
    assert everything()[0]['viewers'] == rows['viewers']


def test_holodule_failure_without_users_alerts_once(world):
    """代わりの取得が1時間に1回でも、異常と復旧を繰り返し知らせない"""
    world.schedule = [listed(1, 1)]
    world.videos = [video(vid(1), OKAYU)]
    world.holodule = requests.ConnectionError()
    now = time.time()
    sent = []
    with patch('holoscope.uploads.find_video_ids', return_value=[vid(1)]) as search:
        for quarter in range(6):
            with patch('holoscope.health.time.time', return_value=now + quarter * 900):
                sent += world.run(resend=False)
    assert search.call_count == 2  # 0分と60分
    assert len(sent) == 1 and '異常' in sent[0]
    assert world.db.execute('SELECT video_id FROM history').fetchall() == [(vid(1),)]
    world.holodule = None
    assert '復旧' in world.run(resend=False)[0]


def test_failed_collection_is_reported_without_users(world, caplog):
    world.schedule = [listed(1, 1)]
    error = HttpError(SimpleNamespace(status=403, reason='secret'), b'')
    with patch.object(FakeYoutube, 'channels', side_effect=error), pytest.raises(SystemExit):
        world.run(resend=False)
    assert world.db.execute('SELECT video_id FROM history').fetchall() == [(vid(1),)]
    assert 'could not collect' in caplog.text and 'secret' not in caplog.text


def test_late_answers_do_not_undo_the_history(world):
    def store():
        return Store(world.path, base64.b64encode(KEY).decode(), lambda _: True)

    def seen(state):
        return [(vid(1), 'h', 't', [], 50, state)]
    slow, fast = store(), store()
    slow.save_history(seen(2), 100)
    fast.save_history(seen(1), 300)
    for late in (200, 300):  # 同じ秒に取得したものは、どちらが新しいか分からない
        slow.save_history(seen(2), late)
    assert tuple(world.db.execute('SELECT state, live_at, ended_at, seen_at FROM history').fetchone()) == (
        1, 100, 300, 300)


def test_numbers_are_kept_for_the_configured_days(world):
    def rows(table):
        return [tuple(r) for r in world.db.execute(f'SELECT * FROM {table} ORDER BY at, 1')]

    def run(after):
        with patch('web_runner.source.time.time', return_value=now + after), \
                patch('web_runner.store.time.time', return_value=now + after):
            world.run(1)

    now = int(arrow.get('2027-01-02T14:59:00+00:00').timestamp())  # 日本時間の23時59分
    began = arrow.get(now).isoformat()
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, actualStartTime=began, concurrentViewers='1234'),
                    video(vid(2), SUBARU, actualStartTime=began),  # 人数を公開していない
                    video(vid(4), SUBARU, actualStartTime=began, concurrentViewers=None),
                    video(vid(3), KORONE, actualStartTime=began, actualEndTime=began,
                          concurrentViewers='9')]
    world.subscribers = {OKAYU: {'subscriberCount': '2000000'}, SUBARU: {'hiddenSubscriberCount': True}}
    run(0)
    assert rows('viewers') == [(vid(1), now, OKAYU, 1234)]
    day = (now + 9 * 3600) // 86400
    assert rows('subscribers') == [(OKAYU, day, now, 2000000)]
    assert {s['id']: s['viewers'] for s in world.state('catalog')['streams']} == {
        vid(1): 1234, vid(2): None, vid(3): None, vid(4): None}
    # 同じ日は上書きし、日本時間で日付が変わると増える
    run(30)
    run(60)
    assert [r[1:3] for r in rows('subscribers')] == [(day, now + 30), (day + 1, now + 60)]
    world.env['YOUTUBE_STATS_DAYS'] = '100'
    run(99 * 86400)
    assert len(rows('viewers')) == 4
    del world.env['YOUTUBE_STATS_DAYS']  # 設定がなければ、規約の30日を超えない
    later = 99 * 86400 + 900
    run(later)
    assert [r[1] for r in rows('viewers')] == [now + 99 * 86400, now + later]
    assert all(r[2] > now + 70 * 86400 for r in rows('subscribers'))
    # 新しく取得できなくなっても、どこにも残らない
    with patch('web_runner.store.time.time', return_value=later + now + 30 * 86400), \
            patch.object(FakeYoutube, 'channels', side_effect=OSError), pytest.raises(SystemExit):
        world.run(resend=False)
    assert rows('viewers') == rows('subscribers') == []
    left = world.db.execute('SELECT key, value FROM runner_state').fetchall()
    assert 'quota' in dict(left) and 'iewers' not in str(left) and 'subscribers' not in str(left)


def test_exact_times_are_refreshed_before_they_expire(world):
    def rows():
        return {r[0]: tuple(r[1:]) for r in world.db.execute(
            'SELECT video_id, started_at, ended_at, at FROM exact_times')}

    def run(days, *users):
        with patch('web_runner.source.time.time', return_value=now + days * 86400), \
                patch('web_runner.store.time.time', return_value=now + days * 86400):
            world.run(*users, resend=False)

    now = int(arrow.get('2027-01-02T12:00:00+00:00').timestamp())
    began, ended = now - 3600, now + 7200
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), SUBARU, actualStartTime=arrow.get(began).isoformat()),
                    video(vid(2), OKAYU, actualStartTime=arrow.get(began).isoformat()),
                    video(vid(3), OKAYU)]  # まだ始まっていない
    run(0, 1)
    assert rows() == {vid(1): (began, 0, now), vid(2): (began, 0, now)}

    # 一覧から消えて、利用者もいなくなった後でも、期限の前に再取得する。なくなった動画の時刻は消す
    world.db.execute('DELETE FROM users')
    world.holodule = [vid(3)]
    world.videos[0]['liveStreamingDetails']['actualEndTime'] = arrow.get(ended).isoformat()
    del world.videos[1]
    run(19)
    assert rows()[vid(1)][-1] == now
    run(20)
    assert rows() == {vid(1): (began, ended, now + 20 * 86400), vid(2): (0, 0, now + 20 * 86400)}
    assert world.db.execute('SELECT length FROM exact_times ORDER BY video_id').fetchall() == [
        (ended - began,), (0,)]
    # 再取得できないまま期限が来たら消す
    with patch('web_runner.source.SharedYoutube.fetch_videos', side_effect=OSError):
        run(45)
        assert rows()
        run(50)
    assert not rows()


def test_refreshing_does_not_bring_back_deleted_videos(world):
    """同期の途中で動画がなくなっても、古い結果と新しい結果が矛盾しない"""
    now = int(time.time())
    old = now - 20 * 86400
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, actualStartTime=arrow.get(now - 3600).isoformat())]
    world.db.executemany('INSERT INTO exact_times VALUES (?, 1, 2, ?)', [(vid(1), old), (vid(2), old)])
    asked = []

    def gone(_, video_ids):
        asked.extend(video_ids)
        return []

    with patch('web_runner.source.SharedYoutube.fetch_videos', gone):
        world.run(1)
    # この回に取得できた動画は再取得せず、再取得してもなかった動画の時刻は消えたままになる
    assert asked == [vid(2)]
    assert [(r[0], r[1]) for r in world.db.execute('SELECT video_id, started_at FROM exact_times')] == [
        (vid(1), now - 3600), (vid(2), 0)]


def test_late_answers_do_not_bring_back_deleted_videos(world):
    def store():
        return Store(world.path, base64.b64encode(KEY).decode(), lambda _: True)

    def times():
        return [tuple(r) for r in world.db.execute('SELECT started_at, ended_at, at FROM exact_times')]
    slow, fast = store(), store()
    slow.save_times(100, [(vid(1), 10, 20)])
    fast.save_times(300, [], {vid(1)})
    for late in (200, 300):  # 別のプロセスが、なくなる前に取得した結果
        slow.save_times(late, [(vid(1), 10, 20)])
    assert times() == [(0, 0, 300)] and fast.old_times(1000, 10) == []
    slow.save_times(400, [(vid(1), 10, 20)])  # また公開された
    assert times() == [(10, 20, 400)]


def test_scheduled_time_is_kept_without_limit(world):
    store = Store(world.path, base64.b64encode(KEY).decode(), lambda _: True)
    for at, start, state in ((100, 1000, 3), (200, 1200, 3), (1300, 1234, 2), (2200, 1234, 1)):
        store.save_history([(vid(1), 'h', 't', ['g'], start, state)], at)
    store.save_history([(vid(2), 'h', 't', [], 1234, 2)], 1300)  # 予定を見ていない
    store.clean(1)
    assert [tuple(r) for r in world.db.execute(
        'SELECT scheduled_at, start_at, finished_at, length FROM history ORDER BY video_id')] == [
            (1200, 1234, 1750, 516), (0, 1234, 0, 0)]


def test_data_that_is_no_longer_updated_is_deleted(world):
    def left():
        return [world.db.execute(f'SELECT count(*) FROM {t}').fetchone()[0] for t in (
            'streams WHERE user_id = 1', "users WHERE id = 1 AND events <> '{}'", 'sessions')]

    def clean(days):
        with patch('web_runner.store.time.time', return_value=now + days * 86400):
            world.run(resend=False)

    now = arrow.utcnow().int_timestamp
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    world.run(1)
    world.db.executemany('INSERT INTO sessions VALUES (?, 1, ?)',
                         [(b'a', now + 86400 * 2), (b'b', now + 86400 * 40)])
    assert left() == [1, 1, 2]
    # 利用を止めた人は、もう同期されない
    world.db.execute('UPDATE users SET blocked = 1')
    world.db.commit()
    clean(0)
    assert left() == [1, 1, 2]
    clean(3)
    assert left() == [1, 0, 1]
    clean(21)
    assert left() == [1, 0, 1]
    clean(23)
    assert left() == [0, 0, 1]


def test_failing_syncs_do_not_keep_old_streams(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    world.run(1)
    world.db.execute('UPDATE users SET streams_at = streams_at - 23 * 86400')
    world.db.commit()
    with patch.object(runner, 'sync_user', side_effect=RuntimeError('x')):
        world.run(1)
    assert world.db.execute('SELECT count(*) FROM streams').fetchone()[0] == 0
    world.run(1)
    assert world.db.execute('SELECT count(*) FROM streams').fetchone()[0] == 1
