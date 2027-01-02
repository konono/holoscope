"""1人分の予定を Google カレンダーに反映し、選ばれた種類だけを Discord に通知する"""

import threading
from functools import cached_property

import arrow
from google.auth.exceptions import RefreshError
from google.auth.transport.requests import Request
from google.oauth2.credentials import Credentials
from googleapiclient.discovery import build
from googleapiclient.errors import HttpError

from holoscope.datamodel import (Configuration, GCalEvent, GoogleCalendarConfiguration,
                                 HoloduleConfiguration, YoutubeConfiguration)
from holoscope.exporter_plugin.google_calendar import SOON_SECONDS, Exporter
from holoscope.health import HealthMonitor
from holoscope.notifier import DiscordNotifier
from holoscope.utils import PAST, GoogleCalendarUtils, create_message

from .pace import paced_request
from .store import Stream

TOKEN_URI = 'https://oauth2.googleapis.com/token'
SOON_HEADING = '配信がもうすぐ開始されます！'
# 15分ごとの起動が少し遅れても通知が漏れないようにする余裕。重複は DB で防ぐ
SOON_MARGIN = 60
# 終わった配信、始まらない配信、中止になった配信を残す日数。画面に出すのは昨日の分まで。
# web/catalog.go の keptFor と同じ
KEEP_DAYS = 2
# Lambda 版が送る通知の見出しと、設定画面の種類の対応
KINDS = {
    '新しい配信が追加されました': 'added',
    '配信開始時刻が変更されました': 'changed',
    '配信が開始されました': 'started',
    SOON_HEADING: 'soon',
}


class Disconnected(Exception):
    """利用者が連携を解除したなどで、Google に接続できない"""


class CalendarMissing(Exception):
    """利用者がカレンダーを削除した"""


def build_calendar(refresh_token, client_id, client_secret, limiter, check):
    credentials = Credentials(None, refresh_token=refresh_token, token_uri=TOKEN_URI,
                              client_id=client_id, client_secret=client_secret)
    try:
        credentials.refresh(Request())
    except RefreshError as e:
        if 'invalid_grant' in str(e):
            raise Disconnected from None
        raise
    return make_service(limiter, check, credentials=credentials)


def make_service(limiter, check, **auth):
    # 接続はスレッド間で共有できないため、利用者ごとに作る
    return build('calendar', 'v3', requestBuilder=paced_request(limiter, check), **auth)


class WebHealth(HealthMonitor):
    """ホロジュールの異常を SQLite に記録し、運営者に通知する"""

    def __init__(self, store, webhook_url=None):
        self.store = store
        self.notifier = DiscordNotifier(webhook_url)
        self._state = store.state('health')
        self._claimed = None
        self._lock = threading.Lock()

    def _update(self, **values):
        self._state.update(values)
        self.store.save_state('health', self._state)

    def reuse(self, fallback):
        """前回の結果を再利用する時は、代替取得をするかどうかも前回に合わせる"""
        self._claimed = fallback

    def claim_fallback(self):
        # 1回の実行では、全員が同じ判断に従う
        with self._lock:
            if self._claimed is None:
                self._claimed = super().claim_fallback()
            return self._claimed


def compact(item):
    """キャッシュを小さくするため、次の同期で比べる項目だけを残す"""
    private = {k: v for k, v in item['extendedProperties']['private'].items()
               if k not in ('title', 'channel_id')}
    return {
        'id': item['id'], 'summary': item['summary'],
        'start': {'dateTime': item['start']['dateTime']}, 'end': {'dateTime': item['end']['dateTime']},
        'extendedProperties': {'private': private}}


class WebCalendar(GoogleCalendarUtils):
    """登録済みの予定のキャッシュがあれば、変更がある時だけ Google につなぐ"""

    def __init__(self, calendar_id, connect, saved=None):
        self.calendar_id = calendar_id
        self.enable_actual_end_time = False
        self.connect = connect
        self.reused = saved is not None
        self.items = dict(saved or {})
        self.failures = 0

    @cached_property
    def calendar_service(self):
        return self.connect()

    def _save(self, item):
        if item:
            self.items[item['id']] = compact(item)
        else:
            self.failures += 1
        return item

    def create_event(self, live_event):
        return self._save(super().create_event(live_event))

    def update_event(self, event_id, live_event):
        return self._save(super().update_event(event_id, live_event))

    def delete_event(self, event):
        deleted = super().delete_event(event)
        if deleted:
            self.items.pop(event.id, None)
        else:
            self.failures += 1
        return deleted

    def get_events(self, past=PAST, **kwargs):
        if self.reused:
            since = arrow.utcnow().shift(days=-past)
            events = [e for e in map(GCalEvent, self.items.values()) if e.end_dateTime > since]
        else:
            try:
                events = super().get_events(past=past, **kwargs)
            except HttpError as e:
                if e.resp.status in (404, 410):
                    raise CalendarMissing from None
                raise
        self.items = {e.id: compact(e._data) for e in events}
        return events


class WebExporter(Exporter):
    """Lambda 版と同じ判断で登録し、通知は送らずに messages へ集める"""

    def __init__(self, user, names, calendar, now):
        self.user = user
        self.now = now
        self.holomenbers = names
        self.google_calendar = calendar
        self.events = calendar.get_events()
        # (種類, 配信の ID) → (開始時刻, 本文)
        self.messages = {}

    def _update_event_if_needed(self, event, live_event):
        super()._update_event_if_needed(event, live_event)
        # 処理の順番で通知が漏れないよう、全員を同じ時刻で判定する
        if 0 < (live_event.scheduled_start_time - self.now).total_seconds() <= SOON_SECONDS + SOON_MARGIN:
            self._collect('soon', SOON_HEADING, live_event)

    def _notify(self, heading, live_event):
        if heading != SOON_HEADING:
            self._collect(KINDS[heading], heading, live_event)

    def _collect(self, kind, heading, live_event):
        self.messages[kind, live_event.id] = (
            int(live_event.scheduled_start_time.timestamp()),
            f'【通知】{heading}\n{create_message(live_event)}')

    def delete_unselected(self):
        """推しから外したメンバーの、これから始まる予定を削除する"""
        for event in list(self.events):
            related = {event.actor, *(event.collaborate or '').split()}
            if event.scheduled_start_time > self.now and not event.actual_start_time and \
                    not related & set(self.holomenbers):
                if self.google_calendar.delete_event(event):
                    self.events.remove(event)


def sync_user(user, members, source, store, connect, api_key, now, reread=False):
    """members は「名前 → チャンネル ID」。結果の状態と、送り先ごとの通知を返す"""
    selected = [name for name, channel_id in members.items() if channel_id in user.channel_ids]
    # 活動を終えてチャンネルがなくなったメンバーがいても、他の推しの同期は続ける
    available = source.available_names(members) if selected else set()
    names = [name for name in selected if name in available]
    config = Configuration(
        holodule=HoloduleConfiguration(holomenbers=names),
        google_calendar=GoogleCalendarConfiguration(calendar_id=user.calendar_id),
        youtube=YoutubeConfiguration(api_key=api_key))

    def connect_to_write():
        store.forget_events(user.id)
        return connect()

    def attempt(saved):
        calendar = WebCalendar(user.calendar_id, connect_to_write, saved)
        exporter = WebExporter(user, selected, calendar, now)
        exporter.delete_unselected()
        events, problem = [], None
        if names:
            events, problem = source.events(config, exporter.get_tracked_ids())
            exporter.create_event(events)
            exporter.delete_duplicate_event(events)
        return calendar, events, problem, exporter.messages

    calendar, events, problem, messages = attempt(None if reread else user.events)
    if calendar.reused and calendar.failures:
        # 利用者が予定を消したなどで、キャッシュと実際のカレンダーがずれている
        calendar, events, problem, more = attempt(None)
        messages = {**messages, **more}

    status = 'partial' if problem or calendar.failures else 'ok'
    streams = with_changes(user, home_streams(events, members), source, store, now)
    store.save_result(user, status, streams,
                      None if calendar.failures else calendar.items, reread=not calendar.reused)
    store.clear_quiet(user)
    return status, [(webhook, list(texts(user, webhook, store, messages))) for webhook in user.webhooks]


def texts(user, webhook, store, messages):
    """種類と本文と、送信の結果を記録する「もうすぐ開始」の (配信の ID, 開始時刻) を返す"""
    messages = {key: value for key, value in messages.items() if key[0] in webhook.kinds}
    added = [video_id for kind, video_id in messages if kind == 'added']
    if user.quiet and added:
        yield 'added', f'【通知】推しの配信を{len(added)}件、カレンダーに追加しました', None
    for (kind, video_id), (start_at, text) in messages.items():
        if kind == 'added' and user.quiet:
            continue
        if kind == 'soon' and not store.claim_soon(webhook.id, video_id, start_at, text):
            continue
        yield kind, text, (video_id, start_at) if kind == 'soon' else None


def with_changes(user, streams, source, store, now):
    """前回の一覧と比べて、変更前の開始予定を付け、一覧から消えた配信のうち画面に残すものを足す"""
    saved = {stream.video_id: stream for stream in store.saved_streams(user.id)}
    result = []
    for stream in streams:
        moved_from, old = 0, saved.get(stream.video_id)
        if old and not stream.started_at:
            moved_from = old.moved_from if old.start_at == stream.start_at else old.start_at
        result.append(stream._replace(moved_from=moved_from))

    known = {stream.video_id for stream in streams}
    since = int(now.shift(days=-KEEP_DAYS).timestamp())
    missing = [s for s in saved.values() if s.video_id not in known and not s.live
               and max(s.start_at, s.started_at) >= since and user.channel_ids & set(s.members.split())]
    # ホロジュールの一覧から消えても、最近の終わった配信は残す
    past = [s.video_id for s in missing if s.ended]
    dropped = source.dropped(past) if past else ()
    # 始まる前に YouTube からなくなった枠は、急に消えたように見えないよう、中止として残す
    upcoming = [s.video_id for s in missing if not s.ended]
    gone = source.gone(upcoming) if upcoming else ()
    result += [s for s in missing if s.video_id in dropped]
    result += [s._replace(canceled=1) for s in missing if s.video_id in gone]
    return result


def home_streams(events, members):
    """画面に出す、終わった配信、配信中、これからの配信を、出演する推しと一緒に返す"""
    # 予定の時刻を過ぎても始まらない配信も返す。外すと、遅れているだけの配信が画面から消えてしまう
    since = arrow.utcnow().shift(days=-KEEP_DAYS)
    return [Stream(e.id, e.title, int(e.scheduled_start_time.timestamp()),
                   int(bool(e.actual_start_time and not e.actual_end_time)), e.channel_id,
                   ' '.join(members[name] for name in e.collaborate or [e.actor]), e.channel_title,
                   int(bool(e.actual_end_time)),
                   int(e.actual_start_time.timestamp()) if e.actual_start_time else 0)
            for e in events
            if e.actual_end_time or e.actual_start_time or e.scheduled_start_time > since]
