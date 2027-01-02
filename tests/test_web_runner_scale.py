"""同時に処理しても、途中で止まっても、予定の重複や取りこぼしがないことを確かめる"""

import base64
import sqlite3
import threading
import time
from types import SimpleNamespace
from unittest.mock import patch

import arrow
import pytest
import requests
from googleapiclient.errors import HttpError
from load_web_runner import FakeGoogle
from test_web_runner import KEY, OKAYU, SUBARU, FakeCalendar, vid, video

from web_runner import __main__ as runner
from web_runner import notify, pace
from web_runner.pace import Limiter
from web_runner.store import LockLost, Store, allowed_by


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
    assert calendar.reads == 2  # 手動の同期は必ず再取得する
    world.db.execute('UPDATE users SET events_until = 1')
    world.run(1)
    assert calendar.reads == 3  # キャッシュの期限が切れたら再取得する


def test_events_deleted_by_the_user_are_restored(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU), video(vid(2), OKAYU)]
    world.run(1)
    calendar.items.clear()
    world.run(1, fresh=False)
    assert len(calendar.items) == 2

    # キャッシュを使った更新が失敗したら、その場で再取得する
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
    groups = notify.combine([('soon', 'a' * 999, 1), ('added', 'b' * 999, None), ('soon', 'c' * 900, 2),
                             ('added', 'd' * 3000, None), ('added', 'e', None)])
    assert [[key for _, _, key in group] for group in groups] == [[1, None], [2], [None], [None]]
    joined = [notify.SEPARATOR.join(text for _, text, _ in group) for group in groups]
    assert [len(text) for text in joined] == [2000, 900, 2000, 1]


def reply(status, **headers):
    return SimpleNamespace(ok=status < 300, status_code=status, headers=headers)


@pytest.mark.parametrize('replies, result, calls', [
    ([reply(429, **{'Retry-After': '0.1'}), reply(204)], 'sent', 2),
    ([requests.ConnectionError(), reply(500), reply(204)], 'sent', 3),
    ([reply(429)] * 3, 'failed', 3), ([requests.ReadTimeout()], 'failed', 1),
    ([reply(400)], 'failed', 1), ([reply(404)], 'gone', 1)])
def test_discord_errors(replies, result, calls):
    limiter = Limiter(1e9)
    with patch('requests.post', side_effect=replies) as post, patch.object(notify.time, 'sleep'), \
            patch.object(limiter, 'pause') as pause:
        assert notify.send('https://discord.example/x', lambda: 'a', limiter) == result
    assert post.call_count == calls and pause.called == any(
        getattr(r, 'status_code', 0) == 429 for r in replies)


def test_deleted_webhook_is_not_used_again(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    with patch.object(world, '_post', return_value=reply(404)) as post:
        world.run(1)
        assert world.db.execute('SELECT failed FROM webhooks').fetchone()[0] == 1
        world.videos.append(video(vid(2), OKAYU))
        world.run(1)
        assert post.call_count == 1


def test_a_deleted_webhook_does_not_stop_the_others(world):
    world.add_user(1, OKAYU)
    world.add_webhook(1, 'friends')
    world.videos = [video(vid(1), OKAYU)]
    posted = []

    def post(url, json, **_):
        posted.append(url.rsplit('/', 1)[1])
        return reply(404 if posted[-1] == '1' else 204)
    with patch.object(world, '_post', post):
        world.run(1)
        world.videos.append(video(vid(2), OKAYU))
        world.run(1)
    assert sorted(posted) == ['1', 'friends', 'friends']


def test_only_the_destination_that_failed_is_resent(world):
    world.add_user(1, OKAYU)
    world.add_webhook(1, 'friends')
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(minutes=12).floor('second'))]
    down, posted = True, []

    def post(url, json, **_):
        if SOON not in json['content']:
            return reply(204)
        name = url.rsplit('/', 1)[1]
        if name == 'friends' and down:
            return reply(503)
        posted.append(name)
        return reply(204)
    with patch.object(world, '_post', post), patch.object(notify.time, 'sleep'):
        world.run(1)
        world.run(1)
        assert posted == ['1']
        down = False
        world.run()
        world.run()
    assert posted == ['1', 'friends']


def test_a_destination_removed_during_a_sync_gets_nothing(world):
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(minutes=12).floor('second'))]
    world.run(1)
    texts = runner.sync_user.__globals__['texts']

    def remove(*args):
        other = sqlite3.connect(world.path, isolation_level=None)
        other.execute('DELETE FROM webhooks')
        other.close()
        return texts(*args)
    with patch('web_runner.sync.texts', remove):
        assert world.run(1) == [] and world.status(1) == 'ok'


def turn_off(world, *kinds):
    """画面での変更と同じく、別の接続で通知の種類を外す"""
    other = sqlite3.connect(world.path, isolation_level=None)
    for kind in kinds:
        other.execute(f'UPDATE webhooks SET {kind} = 0')
    other.close()


def test_types_turned_off_during_a_sync_are_not_sent(world):
    start = arrow.utcnow().shift(minutes=12).floor('second')
    world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU, start)]
    combine = runner.combine

    def late(messages):
        groups = combine(messages)
        assert sorted(kind for kind, _, _ in groups[0]) == ['added', 'soon']
        turn_off(world, 'soon')
        return groups
    world.run(1)  # 1回目は、追加の通知だけが届く
    world.videos.append(video(vid(2), OKAYU, start))
    world.db.execute('DELETE FROM soon_sent')
    with patch.object(runner, 'combine', late):
        sent = world.run(1)
    assert len(sent) == 1 and SOON not in sent[0]
    # 送っていないので、また選べば届く
    world.db.execute('UPDATE webhooks SET soon = 1')
    assert [SOON in text for text in world.run()] == [True]
    assert world.run() == []


def test_types_turned_off_before_a_resend_are_not_sent(world):
    world.add_user(1, OKAYU)
    world.db.execute('INSERT INTO soon_sent (webhook_id, video_id, start_at, retry_at, text)'
                     ' VALUES (1, ?, ?, 1, ?)', (vid(1), int(time.time()) + 600, SOON))
    claim = Store.claim_unsent

    def late(store):
        unsent = claim(store)
        assert unsent
        turn_off(world, 'soon')
        return unsent
    with patch.object(Store, 'claim_unsent', late):
        assert world.run() == []


class Crash(BaseException):
    pass


SOON = '【通知】配信がもうすぐ開始されます！'


def simulate(world, discord, start=10, minutes=31, crash_at=None):
    """本番と同じ周期 (同期は15分、再送は1分ごと) で時刻を進め、通知が届いた分を返す

    discord(分) は、その時刻に Discord が返す応答か例外
    """
    real, begin, delivered = time.time, arrow.utcnow().floor('second'), []
    world.videos = [video(vid(1), OKAYU, begin.shift(minutes=start))]
    world.run(1)  # 予定を登録しておく
    for minute in range(minutes):
        def post(url, json, **_):
            response = discord(minute)
            if isinstance(response, Exception):
                raise response
            if response.ok and SOON in json['content']:
                delivered.append(minute)
            return response
        with patch('time.time', lambda: real() + minute * 60), \
                patch('arrow.utcnow', lambda: begin.shift(minutes=minute)), \
                patch.object(world, '_post', post), patch.object(notify.time, 'sleep'):
            if minute == crash_at:
                # 送信のロックを取得した直後に異常終了し、送信も記録もされなかった
                with patch.object(runner.Runner, 'notify'):
                    world.run(1)
            elif minute % 15 == 0:
                world.run(1)
            else:
                world.run()
    return delivered


@pytest.mark.parametrize('error', [
    requests.ReadTimeout(), requests.ConnectionError(), reply(503), reply(429, **{'Retry-After': '0'})])
def test_soon_arrives_before_the_stream_after_a_failure(world, error):
    world.add_user(1, OKAYU)
    assert simulate(world, lambda minute: error if minute < 3 else reply(204)) == [3]


def test_soon_arrives_before_the_stream_after_a_crash(world):
    world.add_user(1, OKAYU)
    delivered = simulate(world, lambda _: reply(204), crash_at=0)
    assert len(delivered) == 1 and 0 < delivered[0] < 10


def test_soon_is_sent_once_when_discord_works(world):
    world.add_user(1, OKAYU)
    assert simulate(world, lambda _: reply(204)) == [0]


def test_soon_is_not_sent_after_the_stream_started(world):
    world.add_user(1, OKAYU)
    assert simulate(world, lambda minute: reply(503) if minute < 12 else reply(204)) == []


def test_unsent_notices_respect_the_current_settings(world):
    world.add_user(1, OKAYU)

    def discord(minute):
        if minute == 1:
            world_db = sqlite3.connect(world.path)
            with world_db:
                world_db.execute('UPDATE webhooks SET soon = 0')
        return reply(503) if minute < 2 else reply(204)
    assert simulate(world, discord) == []


def test_notices_being_sent_are_not_taken_by_another_process(world):
    world.add_user(1, OKAYU)
    first, second = open_store(world), open_store(world)
    start = int(time.time()) + 600
    assert first.claim_soon(1, 'v', start, 'text') and not second.claim_unsent()
    world.db.execute('UPDATE soon_sent SET retry_at = ?', (int(time.time()) + 1,))
    first.renew()  # 送信の順番待ちが長引いても、期限は切れない
    assert world.db.execute('SELECT retry_at FROM soon_sent').fetchone()[0] > time.time() + 100
    world.db.execute('UPDATE soon_sent SET retry_at = 1')
    world.db.execute('UPDATE users SET blocked = 1')
    assert not second.claim_unsent()  # 利用を停止した人には送らない
    world.db.execute('UPDATE users SET blocked = 0')
    assert second.claim_unsent() == {1: [('soon', 'text', ('v', start))]} and not first.claim_unsent()
    first.finish_soon(1, ('v', start), sent=False)  # 期限切れの後の記録は無視する
    assert not first.claim_unsent()
    second.finish_soon(1, ('v', start), sent=True)
    assert not first.claim_unsent()


def open_store(world, allowed=lambda email: True):
    return Store(world.path, base64.b64encode(KEY), allowed)


def test_an_expired_lock_taken_by_another_process(world):
    world.add_user(1, OKAYU)
    first, second = open_store(world), open_store(world)
    assert first.claim(1) and not second.claim(1)
    first.check_lock(1)
    world.db.execute('UPDATE users SET locked_until = 1')
    assert second.claim(1)
    with pytest.raises(LockLost):
        first.check_lock(1)
    # 先のプロセスは、後のプロセスのロックを延長も解除もせず、結果も上書きしない
    world.db.execute('UPDATE users SET locked_until = ?', (int(time.time()) + 5,))
    first.renew()
    first.release(1)
    first.save_result(first.user(1), 'error')
    assert column(world, 'locked_by') == second.owner and column(world, 'sync_status') == ''
    assert column(world, 'locked_until') <= time.time() + 5
    second.renew()
    assert column(world, 'locked_until') > time.time() + 500


def test_locks_are_renewed_during_a_long_sync(world):
    calendar = world.add_user(1, OKAYU)
    world.videos = [video(vid(1), OKAYU)]
    insert, seen = calendar.insert, []

    def slow(**kwargs):
        with sqlite3.connect(world.path) as db:
            db.execute('UPDATE users SET locked_until = ?', (int(time.time()) + 1,))
        time.sleep(0.3)
        seen.append(open_store(world).claim(1))
        with sqlite3.connect(world.path) as db:
            seen.append(db.execute('SELECT locked_until FROM users').fetchone()[0] > time.time() + 500)
        return insert(**kwargs)
    with patch.object(runner, 'RENEW_SECONDS', 0.05), patch.object(calendar, 'insert', slow):
        world.run(1)
    assert seen == [False, True] and world.status(1) == 'ok'


def test_two_processes_do_not_register_the_same_stream_twice(world):
    """先のプロセスが長く止まって期限が切れ、別のプロセスが同期を終えた後に再開した場合"""
    world.add_user(1, OKAYU)
    world.videos = [video(vid(n), OKAYU) for n in range(4)]
    google, inserts, run = FakeGoogle(0, 0), [], runner.run
    request = google.request

    def pausing(uri, method='GET', **kwargs):
        result = request(uri, method, **kwargs)
        if method == 'POST':
            inserts.append(1)
            if len(inserts) == 2:
                with sqlite3.connect(world.path) as db:
                    db.execute('UPDATE users SET locked_until = 1')
                run([1], envs[0])
        return result
    google.request, envs = pausing, []

    def first(user_ids, env, fresh):
        envs.append(env)
        run(user_ids, env, fresh)
    with patch.object(world, '_connect', google.connect), patch.object(runner, 'run', first):
        world.run(1)
    events = google.calendars['cal1'].values()
    ids = [e['extendedProperties']['private']['video_id'] for e in events]
    assert sorted(ids) == [vid(n) for n in range(4)]
    assert world.status(1) == 'ok' and column(world, 'locked_until') == 0


STOPS = {
    'blocked': 'UPDATE users SET blocked = 1',
    'uninvited': 'DELETE FROM invites',
    'deleted': 'DELETE FROM users',
}


@pytest.fixture(params=STOPS)
def invited(request, world):
    """画面から招待した人の予定と、その利用を止める操作 (同期とは別の接続で行う)"""
    calendar = world.add_user(1, OKAYU)
    world.db.execute("UPDATE users SET email = 'Guest@example.com'")
    world.db.execute("INSERT INTO invites VALUES ('guest@example.com', 0)")

    def stop():
        with sqlite3.connect(world.path) as db:
            db.execute('PRAGMA foreign_keys = ON')
            db.execute(STOPS[request.param])
    return calendar, stop


def test_a_waiting_sync_does_not_start_after_a_stop(world, invited):
    calendar, stop = invited
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(minutes=10))]
    stop()
    assert world.run(1) == [] and calendar.log == []


def test_a_running_sync_stops_before_the_next_request(world, invited):
    _, stop = invited
    world.videos = [video(vid(n), OKAYU) for n in range(4)]
    google, writes = FakeGoogle(0, 0), []
    request = google.request

    def stopping(uri, method='GET', **kwargs):
        if method != 'GET':
            writes.append(method)
            stop()
        return request(uri, method, **kwargs)
    google.request = stopping
    with patch.object(world, '_connect', google.connect):
        assert world.run(1) == []
    assert len(writes) == 1
    assert world.db.execute("SELECT count(*) FROM users WHERE sync_status <> ''").fetchone()[0] == 0


def leave_unsent(world, result):
    """「もうすぐ開始」の通知を、送れなかった状態で残す"""
    world.videos = [video(vid(1), OKAYU, arrow.utcnow().shift(minutes=10))]
    world.run(1)  # 予定を登録しておく
    with patch.object(runner, 'send', lambda *_: result):
        world.run(1)
    assert world.db.execute('SELECT retry_at FROM soon_sent').fetchall() == [(1,)]


def stop_before_sending(stop):
    """送信先を読み終えた後、送る直前に止める"""
    return patch.object(runner, 'combine', side_effect=lambda messages: stop() or notify.combine(messages))


def test_notices_are_not_sent_after_a_stop(world, invited):
    _, stop = invited
    world.videos = [video(vid(1), OKAYU)]
    with stop_before_sending(stop) as stopped:
        assert world.run(1) == []
    assert stopped.call_count == 1


def test_unsent_notices_are_not_resent_after_a_stop(world, invited):
    _, stop = invited
    leave_unsent(world, 'failed')
    with stop_before_sending(stop) as stopped:
        assert world.run() == []
    assert stopped.call_count == 1
    world.db.execute('UPDATE soon_sent SET retry_at = 1')
    assert world.run() == [] and not open_store(world, lambda email: False).claim_unsent()


def test_notices_are_resent_after_resuming(world):
    world.add_user(1, OKAYU)
    leave_unsent(world, 'stopped')
    assert len(world.run()) == 1


def test_allowed_emails_match_the_web_settings():
    allowed = allowed_by({'ALLOWED_EMAILS': ' A@example.com , ', 'ADMIN_EMAILS': 'Boss@example.com'})
    assert allowed('a@EXAMPLE.com') and allowed('boss@example.com')
    assert not allowed('b@example.com') and not allowed('')
    assert allowed_by({'ALLOWED_EMAILS': '*'})('b@example.com')
    assert not allowed_by({'ADMIN_EMAILS': '*'})('b@example.com') and not allowed_by({})('b@example.com')
