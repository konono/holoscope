"""同時に処理しても、途中で止まっても、予定の重複や取りこぼしがないことを確かめる"""

import sqlite3
import threading
import time
from types import SimpleNamespace
from unittest.mock import patch

import arrow
import pytest
from googleapiclient.errors import HttpError
from test_web_runner import OKAYU, SUBARU, FakeCalendar, vid, video

from web_runner import __main__ as runner
from web_runner import notify, pace
from web_runner.pace import Limiter


def column(world, name, user_id=1):
    return world.db.execute(f'SELECT {name} FROM users WHERE id = ?', (user_id,)).fetchone()[0]


class CountingCalendar(FakeCalendar):
    """読み取りの回数と、同時に呼ばれた数を数える"""

    def __init__(self, shared=None, delay=0):
        super().__init__()
        self.reads = self.active = 0
        self.shared = shared or {'now': 0, 'max': 0}
        self.delay = delay
        self.lock = threading.Lock()

    def _do(self, name, action, fail=False):
        call = super()._do(name, action, fail).execute

        def execute():
            with self.lock:
                self.active += 1
                self.reads += name == 'list'
                self.shared['now'] += 1
                self.shared['max'] = max(self.shared['max'], self.shared['now'])
                assert self.active == 1, '1人のカレンダーは順番に更新する'
            time.sleep(self.delay)
            try:
                return call()
            finally:
                with self.lock:
                    self.active -= 1
                    self.shared['now'] -= 1
        return SimpleNamespace(execute=execute)


def test_google_is_contacted_only_when_something_changed(world):
    world.add_user(1, OKAYU)
    calendar = world.calendars['sub1'] = CountingCalendar()
    world.videos = [video(vid(1), OKAYU), video(vid(2), SUBARU)]
    world.run(1)
    assert (calendar.reads, calendar.log) == (1, ['insert'])

    world.disconnected.add('sub1')  # つなごうとすると失敗する
    world.run(1)
    assert world.status(1) == 'ok'

    world.disconnected.clear()
    world.videos[0] = video(vid(1), OKAYU, title='New')
    world.run(1)
    assert (calendar.reads, calendar.log) == (1, ['insert', 'update'])
    world.run(1, fresh=False)
    assert calendar.reads == 2  # 手動の同期は必ず読み直す
    world.db.execute('UPDATE users SET events_until = 1')
    world.run(1)
    assert calendar.reads == 3  # 控えの期限が切れたら読み直す


def test_events_deleted_by_the_user_are_restored(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU), video(vid(2), OKAYU)]
    world.run(1)
    calendar.items.clear()
    world.run(1, fresh=False)
    assert len(calendar.items) == 2

    # 控えを使った更新が失敗したら、その場で読み直す
    removed = calendar.items.popitem()[1]['extendedProperties']['private']['video_id']
    world.videos = [video(v['id'], OKAYU, title='New') for v in world.videos]
    missing = HttpError(SimpleNamespace(status=404, reason='x'), b'')
    update = calendar.update

    def strict(calendarId, eventId, body):
        if eventId not in calendar.items:
            return SimpleNamespace(execute=lambda: (_ for _ in ()).throw(missing))
        return update(calendarId, eventId, body)
    with patch.object(calendar, 'update', strict):
        world.run(1)
    ids = [b['extendedProperties']['private']['video_id'] for b in calendar.items.values()]
    assert sorted(ids) == [vid(1), vid(2)] and removed in ids and world.status(1) == 'ok'


@pytest.mark.parametrize('stop', [TimeoutError, KeyboardInterrupt])
def test_an_interrupted_sync_does_not_create_duplicates(world, stop):
    """Google に登録できた直後に止まっても、次の同期で二重に登録しない"""
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(9), SUBARU)]
    world.run(1)
    assert column(world, 'events_until') > time.time()
    world.videos = [video(vid(n), OKAYU) for n in range(5)]
    insert, calls = calendar.insert, []

    def broken(**kwargs):
        calls.append(1)
        insert(**kwargs).execute()
        if len(calls) == 3:
            raise stop
        return SimpleNamespace(execute=lambda: {'id': 'x', **kwargs['body']})
    with patch.object(calendar, 'insert', broken):
        if stop is TimeoutError:
            world.run(1)
            assert world.status(1) == 'error'
        else:
            with pytest.raises(KeyboardInterrupt):
                world.run(1)
    assert len(calendar.items) == 3 and column(world, 'events_until') == 0
    world.run(1)
    ids = [b['extendedProperties']['private']['video_id'] for b in calendar.items.values()]
    assert sorted(ids) == [vid(n) for n in range(5)]


def test_users_are_synced_in_parallel_up_to_the_setting(world, monkeypatch):
    shared = {'now': 0, 'max': 0}
    for n in range(1, 21):
        world.add_user(n, OKAYU)
        world.calendars[f'sub{n}'] = CountingCalendar(shared, 0.02)
    world.videos = [video(vid(1), OKAYU)]
    world.run(*range(1, 21))
    assert 2 <= shared['max'] <= 5
    assert all(len(c.items) == 1 for c in world.calendars.values())
    assert len(world.youtube.calls) == 3  # 同時に始めても、YouTube からの取得は1回だけ


def test_the_same_user_is_never_synced_twice_at_once(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    world.db.execute('UPDATE users SET locked_until = ?', (int(time.time()) + 100,))
    world.run(1)
    assert not calendar.items and column(world, 'synced_at') == 0
    # 手動の同期は、先の同期が終わるのを待つ
    def finish(_):
        with sqlite3.connect(world.path) as db:
            db.execute('UPDATE users SET locked_until = 0')
    with patch.object(runner.time, 'sleep', finish):
        world.run(1, fresh=False)
    assert len(calendar.items) == 1 and column(world, 'locked_until') == 0


def test_a_stale_lock_expires(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    world.db.execute('UPDATE users SET locked_until = ?', (int(time.time()) - 1,))
    world.run(1)
    assert len(calendar.items) == 1


def test_soon_uses_the_time_the_run_started(world):
    """処理が遅れて配信の開始時刻を過ぎても、通知が漏れない"""
    world.add_user(1, OKAYU)
    start = arrow.utcnow().shift(minutes=10).floor('second')
    world.videos = [video(vid(1), OKAYU, start)]
    world.run(1)
    user = runner.Runner.sync_claimed
    late = arrow.utcnow().shift(minutes=11)
    with patch.object(runner.Runner, 'sync_claimed', autospec=True) as sync_claimed:
        def delayed(self, user_id):
            with patch('arrow.utcnow', return_value=late):
                return user(self, user_id)
        sync_claimed.side_effect = delayed
        assert world.run(1) == ['【通知】配信がもうすぐ開始されます！']


def test_limiter_is_shared_between_threads():
    limiter, times = Limiter(60 * 200), []

    def work():
        for _ in range(5):
            limiter.wait()
            times.append(time.monotonic())
    threads = [threading.Thread(target=work) for _ in range(10)]
    [t.start() for t in threads]
    [t.join() for t in threads]
    assert len(times) == 50 and max(times) - min(times) >= 49 / 200 - 0.01


def http_error(status, content=b''):
    return HttpError(SimpleNamespace(status=status, reason='x'), content)


@pytest.mark.parametrize('method, error, calls', [
    ('GET', http_error(429), 3), ('POST', http_error(429), 3),
    ('POST', http_error(403, b'userRateLimitExceeded'), 3), ('PUT', http_error(503), 3),
    ('POST', http_error(503), 1), ('GET', http_error(403, b'forbidden'), 1), ('GET', http_error(404), 1)])
def test_only_safe_errors_are_retried(method, error, calls):
    request = pace.paced_request(Limiter(1e9))(None, None, 'https://example.com', method=method)
    with patch.object(pace.HttpRequest, 'execute', side_effect=[error, error, {'ok': 1}]) as execute, \
            patch.object(pace.time, 'sleep'):
        try:
            assert request.execute() == {'ok': 1}
        except HttpError:
            pass
    assert execute.call_count == calls


def test_notifications_are_combined_within_the_limit():
    combined = notify.combine(['a' * 900, 'b' * 900, 'c' * 900, 'd' * 3000])
    assert [len(m) for m in combined] == [1802, 900, 2000]


def test_discord_limits_and_deleted_webhooks(world):
    def reply(status, **headers):
        return SimpleNamespace(ok=status < 300, status_code=status, headers=headers)
    limiter = Limiter(1e9)
    with patch('requests.post', side_effect=[reply(429, **{'Retry-After': '0.1'}), reply(204)]) as post:
        start = time.monotonic()
        assert notify.send('https://discord.example/x', ['a'], limiter)
        assert post.call_count == 2 and time.monotonic() - start >= 0.1

    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    with patch.object(world, '_post', return_value=reply(404)) as post:
        world.run(1)
        assert column(world, 'webhook_failed') == 1
        world.videos.append(video(vid(2), OKAYU))
        world.run(1)
        assert post.call_count == 1
