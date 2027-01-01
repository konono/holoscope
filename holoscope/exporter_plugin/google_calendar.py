#!/usr/bin/env python
# -*- coding: utf-8 -*-

import arrow
import logging
import re

from .. import utils
from ..notifier import DiscordNotifier
from ..utils import GoogleCalendarUtils

log = logging.getLogger(__name__)

COLLAB_PATTERN = re.compile(r'^\[(.+?) コラボ\]')
FUTURE = 120
SOON_SECONDS = 900
# 開始からこの時間を過ぎた配信は終了したとみなし、追跡をやめる
TRACK_HOURS = 24


class Exporter(object):
    """Google Calendar に予定を登録し、Discord が設定されていれば通知する"""

    def __init__(self, config) -> None:
        self.holomenbers = config.holodule.holomenbers
        self.google_calendar = GoogleCalendarUtils(config)
        self.events = self.google_calendar.get_events()
        self.notifier = DiscordNotifier(config.discord.webhook_url if config.discord else None)

    def get_tracked_ids(self) -> list:
        """登録済みで、まだ終わっていない可能性のある配信の video_id を返す"""
        since = arrow.utcnow().shift(hours=-TRACK_HOURS)
        return [event.video_id for event in self.events
                if not event.actual_end_time and event.start_dateTime > since]

    def create_event(self, live_events: list) -> None:
        events = {event.video_id: event for event in self.events}
        for live_event in live_events:
            event = events.get(live_event.id)
            if event:
                self._update_event_if_needed(event, live_event)
            else:
                self._create_event_if_possible(live_event)

    def _update_event_if_needed(self, event, live_event):
        start, end = self.google_calendar.get_period(live_event)
        start_changed = start != event.start_dateTime
        if start_changed or end != event.end_dateTime or utils.create_title(live_event) != event.title:
            self.google_calendar.update_event(event.id, live_event)
        else:
            log.info(f'[{live_event.id}]: {live_event.title} is already scheduled.')

        if start_changed and not live_event.actual_start_time:
            self._notify('配信開始時刻が変更されました', live_event)
        elif start_changed and not event.actual_start_time:
            self._notify('配信が開始されました', live_event)
        if 0 < (live_event.scheduled_start_time - arrow.utcnow()).total_seconds() <= SOON_SECONDS:
            self._notify('配信がもうすぐ開始されます！', live_event)

    def _create_event_if_possible(self, live_event):
        if live_event.scheduled_start_time > arrow.utcnow().shift(days=FUTURE):
            log.info(f'[{live_event.id}]: {live_event.title} was not scheduled, ' +
                     f'because it is {FUTURE} days away.')
            return
        if self.google_calendar.create_event(live_event):
            self._notify('新しい配信が追加されました', live_event)

    def _notify(self, heading, live_event):
        self.notifier.send(f'【通知】{heading}\n{utils.create_message(live_event)}')

    def delete_duplicate_event(self, live_events: list):
        """推しの主配信と同時刻に登録済みのコラボ予定を削除する"""
        primary = {(e.actor, e.scheduled_start_time) for e in live_events
                   if not e.collaborate and e.actor in self.holomenbers}
        for event in self.events:
            match = COLLAB_PATTERN.match(event.title)
            if not match:
                continue
            members = re.split(r'[,\s]+', match.group(1))
            if any((member, event.scheduled_start_time) in primary for member in members):
                self.google_calendar.delete_event(event)
