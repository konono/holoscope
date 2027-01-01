"""1人分の予定を Google カレンダーに反映し、選ばれた種類だけを Discord に通知する"""

import arrow
from google.auth.exceptions import RefreshError
from google.auth.transport.requests import Request
from google.oauth2.credentials import Credentials
from googleapiclient.discovery import build
from googleapiclient.errors import HttpError

from holoscope.datamodel import (Configuration, GoogleCalendarConfiguration, HoloduleConfiguration,
                                 YoutubeConfiguration)
from holoscope.exporter_plugin.google_calendar import Exporter
from holoscope.health import HealthMonitor
from holoscope.notifier import DiscordNotifier
from holoscope.utils import GoogleCalendarUtils

from .source import SharedImporter

TOKEN_URI = 'https://oauth2.googleapis.com/token'
# Lambda 版が送る通知の見出しと、設定画面の種類の対応
KINDS = {
    '新しい配信が追加されました': 'added',
    '配信開始時刻が変更されました': 'changed',
    '配信が開始されました': 'started',
    '配信がもうすぐ開始されます！': 'soon',
}


class Disconnected(Exception):
    """利用者が連携を解除したなどで、Google に接続できない"""


class CalendarMissing(Exception):
    """利用者がカレンダーを削除した"""


def build_calendar(refresh_token, client_id, client_secret):
    credentials = Credentials(None, refresh_token=refresh_token, token_uri=TOKEN_URI,
                              client_id=client_id, client_secret=client_secret)
    try:
        credentials.refresh(Request())
    except RefreshError as e:
        if 'invalid_grant' in str(e):
            raise Disconnected from None
        raise
    return build('calendar', 'v3', credentials=credentials)


class WebHealth(HealthMonitor):
    """ホロジュールの異常を SQLite に記録し、運営者に通知する"""

    def __init__(self, store, webhook_url=None):
        self.store = store
        self.notifier = DiscordNotifier(webhook_url)
        self._state = store.state('health')
        self._claimed = None

    def _update(self, **values):
        self._state.update(values)
        self.store.save_state('health', self._state)

    def reuse(self, fallback):
        """前回の結果を使い回す時は、代替取得をするかどうかも前回に合わせる"""
        self._claimed = fallback

    def claim_fallback(self):
        # 1回の実行では、全員が同じ判断に従う
        if self._claimed is None:
            self._claimed = super().claim_fallback()
        return self._claimed


class WebCalendar(GoogleCalendarUtils):
    """失敗した件数を数え、画面に結果を出せるようにする"""

    def __init__(self, calendar_id, service):
        self.calendar_id = calendar_id
        self.enable_actual_end_time = False
        self.calendar_service = service
        self.failures = 0

    def _count(self, result):
        self.failures += not result
        return result

    def create_event(self, live_event):
        return self._count(super().create_event(live_event))

    def update_event(self, event_id, live_event):
        return self._count(super().update_event(event_id, live_event))

    def delete_event(self, event):
        return self._count(super().delete_event(event))

    def get_events(self, **kwargs):
        try:
            return super().get_events(**kwargs)
        except HttpError as e:
            if e.resp.status in (404, 410):
                raise CalendarMissing from None
            raise


class WebExporter(Exporter):
    def __init__(self, user, names, calendar, store):
        self.user = user
        self.store = store
        self.holomenbers = names
        self.google_calendar = calendar
        self.events = calendar.get_events()
        self.notifier = DiscordNotifier(user.webhook_url)
        self.added = 0

    def _notify(self, heading, live_event):
        kind = KINDS[heading]
        if not self.user.notify[kind]:
            return
        if kind == 'added' and self.user.quiet:
            self.added += 1
            return
        if kind == 'soon' and not self.store.claim_soon(
                self.user.id, live_event.id, int(live_event.scheduled_start_time.timestamp())):
            return
        super()._notify(heading, live_event)

    def notify_summary(self):
        if self.added:
            self.notifier.send(f'【通知】推しの配信を{self.added}件、カレンダーに追加しました')

    def delete_unselected(self):
        """推しから外したメンバーの、これから始まる予定を削除する"""
        now = arrow.utcnow()
        for event in list(self.events):
            related = {event.actor, *(event.collaborate or '').split()}
            if event.scheduled_start_time > now and not event.actual_start_time and \
                    not related & set(self.holomenbers):
                if self.google_calendar.delete_event(event):
                    self.events.remove(event)


def sync_user(user, members, source, store, service, api_key):
    """members は「名前 → チャンネル ID」。結果の状態を返す"""
    selected = [name for name, channel_id in members.items() if channel_id in user.channel_ids]
    exporter = WebExporter(user, selected, WebCalendar(user.calendar_id, service), store)
    exporter.delete_unselected()

    events, problem = [], None
    # 活動を終えてチャンネルがなくなったメンバーがいても、他の推しの同期は続ける
    available = source.available_names(members) if selected else set()
    names = [name for name in selected if name in available]
    if names:
        config = Configuration(
            holodule=HoloduleConfiguration(holomenbers=names),
            google_calendar=GoogleCalendarConfiguration(calendar_id=user.calendar_id),
            youtube=YoutubeConfiguration(api_key=api_key))
        importer = SharedImporter(config, source, known_ids=exporter.get_tracked_ids())
        events, problem = importer.live_events, importer.problem
        exporter.create_event(events)
        exporter.delete_duplicate_event(events)
        exporter.notify_summary()

    status = 'partial' if problem or exporter.google_calendar.failures else 'ok'
    store.save_result(user, status, upcoming(events))
    store.clear_quiet(user)
    return status


def upcoming(events):
    """画面に出す、配信中とこれからの配信を返す"""
    now = arrow.utcnow()
    return [(e.id, f'{e.channel_title}: {e.title}', int(e.scheduled_start_time.timestamp()),
             int(bool(e.actual_start_time)))
            for e in events
            if not e.actual_end_time and (e.actual_start_time or e.scheduled_start_time > now)]
