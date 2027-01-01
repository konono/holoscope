#!/usr/bin/env python
# -*- coding: utf-8 -*-

import importlib
import logging
import socket

from googleapiclient.discovery import build

from holoscope.config import ConfigLoader
from holoscope.health import HealthMonitor
from holoscope.notifier import DiscordNotifier

YOUTUBE_API_SERVICE_NAME = 'youtube'
YOUTUBE_API_VERSION = 'v3'
IMPOTER_PLUGIN_DIR = "holoscope.importer_plugin"
EXPOTER_PLUGIN_DIR = "holoscope.exporter_plugin"

log = logging.getLogger(__name__)
timeout_in_sec = 5
socket.setdefaulttimeout(timeout_in_sec)


class Holoscope(object):
    def __init__(self, config, force_fallback=False):
        self.cnf = config
        self.force_fallback = force_fallback

    def run(self):
        if self.cnf.general.dry_run:
            self._dry_run()
            return

        discord = self.cnf.discord
        webhook_url = (discord.alert_webhook_url or discord.webhook_url) if discord else None
        health = HealthMonitor(self.cnf, DiscordNotifier(webhook_url))
        try:
            exporter = self._load(EXPOTER_PLUGIN_DIR, self.cnf.general.exporter_plugin).Exporter(self.cnf)
            importer = self._import(known_ids=exporter.get_tracked_ids(), health=health)
            exporter.create_event(importer.live_events)
            exporter.delete_duplicate_event(importer.live_events)
        except Exception as e:
            try:
                health.report_error(e)
            except Exception:
                log.exception('Failed to report an error')
            raise
        health.report(importer.problem, importer.program_count)

    def _dry_run(self):
        importer = self._import(force_fallback=self.force_fallback)
        self._print_events(importer.live_events)
        if importer.problem:
            # CI で異常に気づけるよう、失敗として終了する
            raise SystemExit(importer.problem)

    @staticmethod
    def _load(directory, plugin):
        return importlib.import_module(f'{directory}.{plugin}')

    def _import(self, **kwargs):
        youtube = build(
            YOUTUBE_API_SERVICE_NAME,
            YOUTUBE_API_VERSION,
            developerKey=self.cnf.youtube.api_key
        )
        return self._load(IMPOTER_PLUGIN_DIR, self.cnf.general.importer_plugin).Importer(
            self.cnf, youtube, **kwargs)

    @staticmethod
    def _print_events(events):
        print(f'{len(events)} events found (dry-run: nothing was written)')
        for event in sorted(events, key=lambda e: e.scheduled_start_time):
            start = event.scheduled_start_time.to('Asia/Tokyo').format('YYYY-MM-DD HH:mm')
            collab = f' [{" ".join(event.collaborate)} コラボ]' if event.collaborate else ''
            print(f'{start} {event.actor}{collab} {event.title} https://www.youtube.com/watch?v={event.id}')


if __name__ == '__main__':
    config = ConfigLoader()
    holoscope = Holoscope(config)
    holoscope.run()
