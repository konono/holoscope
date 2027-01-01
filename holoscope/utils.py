#!/usr/bin/env python
# -*- coding: utf-8 -*-

import arrow
import boto3
import logging
import os.path
import socket
import textwrap

from .datamodel import GCalEvent
from .token_manager import TokenManager

from datetime import datetime
from datetime import timedelta

from googleapiclient.discovery import build
from googleapiclient.errors import HttpError

from icalendar import Calendar
from icalendar import Event


log = logging.getLogger(__name__)
timeout_in_sec = 5
socket.setdefaulttimeout(timeout_in_sec)

CALENDAR_API_SERVICE_NAME = 'calendar'
CALENDAR_API_VERSION = 'v3'
SCOPES = ['https://www.googleapis.com/auth/calendar']
TZ = "Asia/Tokyo"
ISO861FORMAT = 'YYYY-MM-DDTHH:mm:ss.SSSSSS'
LINEFORMAT = 'YYYY/MM/DD HH:mm:ss'
PAST = 7
FUTURE = 120


def create_title(live_event):
    if live_event.collaborate:
        title = (f'[{" ".join(live_event.collaborate)} コラボ] ' +
                 f'{live_event.channel_title}: {live_event.title}')
    else:
        title = f'{live_event.channel_title}: {live_event.title}'
    return title


def create_event_dateTime(live_event, time_format):
    start_time = live_event.actual_start_time or live_event.scheduled_start_time
    end_time = live_event.actual_end_time or start_time + timedelta(hours=1)

    if time_format == LINEFORMAT:
        start_dateTime = start_time.to(TZ).format(time_format)
        end_dateTime = end_time.to(TZ).format(time_format)
    elif time_format == ISO861FORMAT:
        start_dateTime = start_time.format(time_format) + 'Z'
        end_dateTime = end_time.format(time_format) + 'Z'

    return start_dateTime, end_dateTime


def create_message(live_event):
    start_dateTime, _ = create_event_dateTime(live_event, LINEFORMAT)
    return (f'タイトル: {create_title(live_event)}\n'
            f'チャンネル: {live_event.channel_title}\n'
            f'開始時刻: {start_dateTime}\n'
            f'配信URL: https://www.youtube.com/watch?v={live_event.id}')


class YoutubeUtils():
    def __init__(self, youtube_instance):
        self.youtube = youtube_instance

    def get_upcoming_videos_from_ch(self, channel_id: str, max_results: int = 5) -> list:
        response = self.youtube.search().list(channelId=channel_id, part='id',
                                              order='date', type='video',
                                              eventType='upcoming',
                                              maxResults=max_results).execute()
        video_ids = [item['id']['videoId'] for item in response.get('items', [])]
        return video_ids

    def get_live_event(self, video_id: list) -> list:
        part = 'snippet,liveStreamingDetails'
        video_response = self.youtube.videos().list(id=video_id,
                                                    part=part).execute()
        try:
            video_response = video_response.get('items')[0]
        except IndexError:
            video_response = None
        return video_response

    def get_live_events(self, video_ids: list) -> list:
        part = 'snippet,liveStreamingDetails'
        video_response = self.youtube.videos().list(id=','.join(video_ids),
                                                    part=part).execute()
        return video_response.get('items', [])

    def get_channels(self, channel_ids: list) -> list:
        part = 'snippet,contentDetails,statistics'
        response = self.youtube.channels().list(id=','.join(channel_ids),
                                                part=part).execute()
        return response.get('items', [])


class GoogleCalendarUtils:
    def __init__(self, config):
        self.calendar_id = config.google_calendar.calendar_id
        self.enable_actual_end_time = config.google_calendar.enable_actual_end_time
        token_manager = TokenManager(config, token_type='google_calendar')
        self.calendar_service = build(
            CALENDAR_API_SERVICE_NAME,
            CALENDAR_API_VERSION,
            credentials=token_manager._get_token())

    def get_period(self, live_event):
        """カレンダーに登録する開始・終了時刻を返す"""
        start = live_event.actual_start_time or live_event.scheduled_start_time
        end = start.shift(hours=1)
        if self.enable_actual_end_time and live_event.actual_end_time:
            end = live_event.actual_end_time
        return start, end

    def _create_event_data(self, live_event):
        title = create_title(live_event)
        start_dateTime, end_dateTime = (t.format(ISO861FORMAT) + 'Z' for t in self.get_period(live_event))
        # 予定のタイトル
        summary = f'{title}'
        description = textwrap.dedent(f'''
        チャンネル: {live_event.channel_title}
        タイトル: {live_event.title}

        配信URL: https://www.youtube.com/watch?v={live_event.id}
        '''[1:-1])
        # 予定の開始時刻
        start_time = {
            'dateTime': start_dateTime,
            'timeZone': TZ
        }
        end_time = {
                'dateTime': end_dateTime,
                'timeZone': TZ
            }
        extended_property = {
            "private": {
                "video_id": live_event.id,
                "title": live_event.title,
                "channel_id": live_event.channel_id,
                "actor": live_event.actor,
                "scheduled_start_time": live_event.scheduled_start_time.format(ISO861FORMAT),
            }
        }
        if live_event.collaborate:
            extended_property["private"]["collaborate"] = " ".join(live_event.collaborate)
        if live_event.actual_start_time:
            extended_property["private"]["actual_start_time"] = live_event.actual_start_time.\
                    format(ISO861FORMAT)
        if live_event.actual_end_time:
            extended_property["private"]["actual_end_time"] = live_event.actual_end_time.\
                    format(ISO861FORMAT)
        body = {
                'summary': summary,
                'description': description,
                'start': start_time,
                'end': end_time,
                'extendedProperties': extended_property
            }
        return body

    def create_event(self, live_event):
        body = self._create_event_data(live_event)
        try:
            created_event = self.calendar_service.events().insert(
                    calendarId=self.calendar_id, body=body).execute()
            log.info(f'[{live_event.id}]: Event created {created_event.get("htmlLink")}')
        except HttpError as error:
            log.error(f'An error occurred: {error}')
            created_event = None
        return created_event

    def update_event(self, event_id, live_event):
        body = self._create_event_data(live_event)
        try:
            updated_event = self.calendar_service.events().update(
                    calendarId=self.calendar_id, eventId=event_id, body=body).execute()
            log.info(f'[{live_event.id}]: Event updated {live_event.title}')
            log.info(f'[{live_event.id}]: Event updated url is {updated_event.get("htmlLink")}')
        except HttpError as error:
            log.error(f'An error occurred: {error}')
            updated_event = None
        return updated_event

    def delete_event(self, event) -> bool:
        try:
            self.calendar_service.events().delete(
                calendarId=self.calendar_id, eventId=event.id).execute()
        except HttpError as error:
            log.error(f'An error occurred: {error}')
            return False
        log.info(f'[{event.video_id}]: Event deleted {event.title}')
        return True

    def get_events(self, past: int = PAST, future: int = FUTURE) -> list:
        """このアプリが登録した予定を取得する。

        取得に失敗した場合、空リストを返すと予定を重複登録してしまうため例外を送出する。
        """
        now = arrow.utcnow()
        params = {
            'calendarId': self.calendar_id,
            'timeMin': now.shift(days=-past).format(ISO861FORMAT) + 'Z',
            'timeMax': now.shift(days=future).format(ISO861FORMAT) + 'Z',
            'maxResults': 250,
            'singleEvents': True,
            'orderBy': 'startTime',
        }
        items = []
        while True:
            response = self.calendar_service.events().list(**params).execute()
            items += response.get('items', [])
            if not response.get('nextPageToken'):
                break
            params['pageToken'] = response['nextPageToken']
        # 手動で登録された予定は対象外
        events = [GCalEvent(item) for item in items
                  if 'video_id' in item.get('extendedProperties', {}).get('private', {})]
        log.info(f'{len(events)} events found in the calendar.')
        return events


class S3Utils:
    def __init__(self, config):
        self.s3 = boto3.client('s3',
                               aws_access_key_id=config.aws.access_key_id,
                               aws_secret_access_key=config.aws.secret_access_key)
        self.s3_bucket = config.aws.s3_bucket

    def _create_ics(self, live_event) -> str:
        title = create_title(live_event)
        start_dateTime, end_dateTime = create_event_dateTime(live_event, LINEFORMAT)
        cal = Calendar()
        cal.creator = 'Hololine'
        cal.add('prodid', '-//Okayun Calendar//product//ja//')
        cal.add('version', '2.0')
        cal.add('calscale', 'GREGORIAN')
        cal.add('method', 'REQUEST')

        # イベント作成
        event = Event()
        event.add('summary', f'{title}')
        event.add('dtstart', datetime.strptime(start_dateTime, '%Y/%m/%d %H:%M:%S'))
        event.add('dtend', datetime.strptime(end_dateTime, '%Y/%m/%d %H:%M:%S'))
        event.add('description', textwrap.dedent(f'''
        タイトル: {title}
        チャンネル: {live_event.channel_title}
        配信URL: https://www.youtube.com/watch?v={live_event.id}
        '''[1:-1]))
        cal.add_component(event)

        # icsファイル作成
        path = f'/tmp/{live_event.id}.ics'
        f = open(path, 'wb')
        f.write(cal.to_ical())
        f.close()
        return path

    def _ics_upload(self, path) -> str:
        file_name = os.path.basename(path)
        self.s3.upload_file(path, self.s3_bucket, file_name)
        return file_name

    def create_presigned_url(self, live_event) -> str:
        path = self._create_ics(live_event)
        bucket_key = self._ics_upload(path)
        presigned_url = self.s3.generate_presigned_url(
            ClientMethod='get_object',
            Params={'Bucket': self.s3_bucket, 'Key': bucket_key},
            ExpiresIn=86400,
            HttpMethod='GET')
        return presigned_url
