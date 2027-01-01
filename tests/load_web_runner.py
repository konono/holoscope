"""偽の Google と Discord を相手に、大人数の同期にかかる時間を測る

    uv run python tests/load_web_runner.py --users 1000 --threads 5

通信は待ち時間だけを再現する。API クライアントの処理は本物と同じコードが動く。
"""

import argparse
import json
import logging
import pathlib
import random
import resource
import sys
import tempfile
import threading
import time
from types import SimpleNamespace
from unittest.mock import patch

import httplib2

sys.path[:0] = [str(pathlib.Path(__file__).parent), str(pathlib.Path(__file__).parent.parent)]

import arrow  # noqa: E402
from test_web_runner import GONE, MEMBERS, FakeYoutube, World, video  # noqa: E402

from web_runner import __main__ as runner  # noqa: E402
from web_runner import sync  # noqa: E402


class FakeGoogle:
    def __init__(self, delay, limited):
        self.delay, self.limited = delay, limited
        self.calendars, self.times, self.lock = {}, [], threading.Lock()

    def connect(self, refresh_token, client_id, client_secret, limiter, check):
        time.sleep(self.delay / 2)
        return sync.make_service(limiter, check, http=self)

    def request(self, uri, method='GET', body=None, headers=None, **_):
        with self.lock:
            self.times.append(time.monotonic())
        time.sleep(self.delay)
        if random.random() < self.limited:
            return httplib2.Response({'status': 429}), b'{}'
        parts = uri.split('?')[0].split('/')
        events = self.calendars.setdefault(parts[parts.index('calendars') + 1], {})
        result = {}
        if method == 'GET':
            result = {'items': list(events.values())}
        elif method == 'DELETE':
            del events[parts[-1]]
        else:
            event_id = parts[-1] if method == 'PUT' else f'e{random.getrandbits(64):x}'
            result = events[event_id] = {'id': event_id, **json.loads(body)}
        return httplib2.Response({'status': 200}), json.dumps(result).encode()

    def busiest_minute(self):
        times, start, most = sorted(self.times), 0, 0
        for end, at in enumerate(times):
            while at - times[start] >= 60:
                start += 1
            most = max(most, end - start + 1)
        return most


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--users', type=int, default=1000)
    parser.add_argument('--threads', type=int, default=5)
    parser.add_argument('--favorites', type=int, default=10)
    parser.add_argument('--delay', type=float, default=0.4)
    args = parser.parse_args()
    logging.disable(logging.CRITICAL)
    random.seed(1)
    # チャンネルがなくなったメンバーの配信は登録されないため、除いておく
    channels = [c for c in MEMBERS.values() if c != GONE]
    now = arrow.utcnow().floor('second')
    videos = [video(f'video{n:06d}', random.choice(channels), now.shift(minutes=random.randint(60, 4000)))
              for n in range(190)]

    with tempfile.TemporaryDirectory() as folder:
        world = World(pathlib.Path(folder) / 'load.db')
        world.db.execute('PRAGMA journal_mode = WAL')
        world.db.execute('BEGIN')
        for n in range(1, args.users + 1):
            world.add_user(n, *random.sample(channels, args.favorites))
        world.db.execute('COMMIT')
        google = FakeGoogle(args.delay, 0.005)
        env = {'DATABASE_PATH': str(world.path), 'ENCRYPTION_KEY': 'A' * 43 + '=', 'YOUTUBE_API_KEY': 'k',
               'GOOGLE_CLIENT_ID': 'i', 'GOOGLE_CLIENT_SECRET': 's', 'SYNC_THREADS': str(args.threads),
               'ALLOWED_EMAILS': '*'}

        def post(*_, **__):
            time.sleep(google.delay / 2)
            return SimpleNamespace(ok=True)

        def measure(name, changed):
            google.times.clear()
            for v in random.sample(videos, changed):
                v['snippet']['title'] += '!'
            wall, cpu = time.monotonic(), time.process_time()
            with patch.object(runner, 'build', return_value=FakeYoutube(videos)), \
                    patch.object(runner, 'build_calendar', google.connect), \
                    patch('requests.get', world._get), patch('requests.post', post):
                runner.run(range(1, args.users + 1), env)
            wall, cpu = time.monotonic() - wall, time.process_time() - cpu
            print(f'{name}: {wall:6.1f}s  cpu {cpu:5.1f}s  google {len(google.times):6d} calls '
                  f'(busiest minute {google.busiest_minute()})', flush=True)

        print(f'{args.users} users, {args.threads} threads, {args.favorites} favorites')
        world.videos = videos
        # 全員の予定がそろった状態から始める
        setup, google.delay, google.limited = (google.delay, google.limited), 0, 0
        with patch.object(runner, 'Limiter', lambda _: SimpleNamespace(
                wait=lambda: None, pause=lambda _: None)):
            measure('first sync (no delay)', 0)
        google.delay, google.limited = setup
        measure('nothing changed      ', 0)
        measure('2 streams changed    ', 2)
        measure('20 streams changed   ', 20)

        statuses = world.db.execute('SELECT sync_status, count(*) FROM users GROUP BY 1').fetchall()
        wrong = 0
        favorites = {}
        for user_id, channel in world.db.execute('SELECT * FROM favorites'):
            favorites.setdefault(user_id, set()).add(channel)
        for user_id, chosen in favorites.items():
            registered = sorted(
                (e['extendedProperties']['private']['video_id'], e['summary'])
                for e in google.calendars[f'cal{user_id}'].values())
            wrong += registered != sorted(
                (v['id'], f"{v['snippet']['channelTitle']}: {v['snippet']['title']}")
                for v in videos if v['snippet']['channelId'] in chosen)
    unit = 2 ** 20 if sys.platform == 'darwin' else 2 ** 10
    rss = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss // unit
    print(f'statuses {dict(statuses)}, calendars that differ {wrong}, max memory {rss} MB')
    sys.exit(1 if wrong else 0)


if __name__ == '__main__':
    main()
