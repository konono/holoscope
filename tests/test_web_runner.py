import base64
import json
import pathlib
import re
import sqlite3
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
from web_runner import sync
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

    def _list(self, kind, items, ids):
        ids = ids.split(',')
        assert len(ids) <= 50
        self.calls.append((kind, len(ids)))
        return SimpleNamespace(execute=lambda: {'items': [items[i] for i in ids if i in items]})

    def videos(self):
        return SimpleNamespace(list=lambda id, part: self._list('videos', self.data, id))

    def channels(self):
        channels = {c: {'id': c, 'snippet': {'customUrl': f'@handle{n}'}}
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
            self.items[f'e{len(self.log)}'] = body
            return body
        return self._do('insert', action, self.fail_insert)

    def update(self, calendarId, eventId, body):
        return self._do('update', lambda: self.items.update({eventId: body}) or body)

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
        self.youtube = None
        self.disconnected = set()

    def add_user(self, user_id, *channels, quiet=0, webhook=True):
        sub = f'sub{user_id}'
        self.db.execute(
            'INSERT INTO users (id, google_sub, email, refresh_token, calendar_id, created_at,'
            ' discord_webhook, quiet) VALUES (?, ?, ?, ?, ?, 0, ?, ?)',
            (user_id, sub, 'x@example.com', seal(sub, f'refresh_token:{sub}'), f'cal{user_id}',
             seal(f'https://discord.example/{user_id}', f'discord_webhook:{sub}') if webhook else None,
             quiet))
        self.choose(user_id, *channels)
        self.calendars[sub] = FakeCalendar()
        return self.calendars[sub]

    def choose(self, user_id, *channels):
        self.db.execute('DELETE FROM favorites WHERE user_id = ?', (user_id,))
        self.db.executemany('INSERT INTO favorites VALUES (?, ?)', [(user_id, c) for c in channels])

    def status(self, user_id):
        return self.db.execute('SELECT sync_status FROM users WHERE id = ?', (user_id,)).fetchone()[0]

    def _connect(self, refresh_token, *_):
        if refresh_token in self.disconnected:
            raise sync.Disconnected
        return self.calendars[refresh_token]

    def _get(self, url, **_):
        if isinstance(self.holodule, Exception):
            raise self.holodule
        ids = self.holodule if self.holodule is not None else [v['id'] for v in self.videos]
        return SimpleNamespace(text=''.join(f'https://www.youtube.com/watch?v={i} ' for i in ids),
                               raise_for_status=lambda: None)

    def _post(self, url, json, **_):
        self.sent.append((url.rsplit('/', 1)[1], json['content'].split('\n')[0]))
        return SimpleNamespace(ok=True)

    def run(self, *user_ids):
        self.sent.clear()
        self.youtube = FakeYoutube(self.videos)
        env = {'DATABASE_PATH': str(self.path), 'ENCRYPTION_KEY': base64.b64encode(KEY).decode(),
               'YOUTUBE_API_KEY': 'k', 'GOOGLE_CLIENT_ID': 'i', 'GOOGLE_CLIENT_SECRET': 's',
               'ALERT_WEBHOOK_URL': 'https://discord.example/admin'}
        with patch.object(runner, 'build', return_value=self.youtube), \
                patch.object(runner, 'build_calendar', self._connect), \
                patch('requests.get', self._get), patch('requests.post', self._post):
            runner.run(list(user_ids), env)
        return [text for _, text in self.sent]


@pytest.fixture
def world(tmp_path):
    return World(tmp_path / 'test.db')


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
        ('channels', 39), ('channels', 50), ('videos', 10), ('videos', 50)]
    assert {to for to, _ in world.sent} == {'1', '5'}


def test_errors_are_logged_without_their_message(world, caplog):
    world.add_user(1, OKAYU).events = MagicMock(side_effect=ValueError('secret'))
    world.run(1)
    assert 'ValueError' in caplog.text and 'secret' not in caplog.text


def test_notification_types_can_be_turned_off(world):
    world.add_user(1, OKAYU)
    world.db.execute('UPDATE users SET notify_added = 0')
    world.videos = [video(vid(1), OKAYU)]
    assert world.run(1) == []
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(hours=7).floor('second'))]
    assert world.run(1) == ['【通知】配信開始時刻が変更されました']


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
    assert world.db.execute('SELECT video_id, live FROM streams ORDER BY video_id').fetchall() == [
        (vid(1), 0), (vid(2), 1)]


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
    assert json.loads(world.db.execute('SELECT value FROM runner_state').fetchone()[0])['healthy']


def test_users_without_a_calendar_are_skipped(world):
    world.add_user(1, OKAYU)
    world.db.execute("UPDATE users SET calendar_id = ''")
    world.run(1, 99)
    assert world.status(1) == ''


def test_refresh_errors():
    cases = {'invalid_grant: revoked': sync.Disconnected, 'server error': RefreshError}
    for message, expected in cases.items():
        with patch.object(sync.Credentials, 'refresh', side_effect=RefreshError(message)):
            with pytest.raises(expected):
                sync.build_calendar('r', 'i', 's')


def test_missing_database_is_not_created(tmp_path):
    with pytest.raises(sqlite3.OperationalError):
        Store(tmp_path / 'none.db', base64.b64encode(KEY))
    assert not list(tmp_path.iterdir())
