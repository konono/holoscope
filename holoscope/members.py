#!/usr/bin/env python
# -*- coding: utf-8 -*-

import pathlib
import re

import toml

from .errors import ConfigrationError

MEMBERS_FILE = pathlib.Path(__file__).with_name('members.toml')


def load_members() -> dict:
    return toml.load(MEMBERS_FILE)


class FavoriteMembers(object):
    """推しのチャンネルと、タイトル・概要欄での言及を判定する"""

    def __init__(self, names, youtube_utils):
        members = load_members()
        unknown = [name for name in names if name not in members]
        if unknown:
            raise ConfigrationError(f'{unknown} was not found in {MEMBERS_FILE.name}')
        self.names = {members[name]: name for name in names}
        # ハンドルは変更されうるため、毎回 API から取得する
        channels = youtube_utils.get_channels(list(self.names))
        handles = {c['id']: c['snippet'].get('customUrl') for c in channels}
        missing = [name for channel_id, name in self.names.items() if not handles.get(channel_id)]
        if missing:
            raise ConfigrationError(f'The YouTube handle of {missing} was not found')
        self.patterns = {
            # 「@handleさん」のように直後に日本語が続く場合も一致させ、より長い別ハンドルは除外する
            name: re.compile(rf'{re.escape(handles[channel_id])}(?![a-z0-9_]|[.\-][a-z0-9_])|{channel_id}',
                             re.IGNORECASE)
            for channel_id, name in self.names.items()}

    def find_owner(self, snippet):
        """推し本人の枠なら名前を返す"""
        return self.names.get(snippet['channelId'])

    def find_mentioned(self, snippet) -> list:
        """タイトルか概要欄で言及されている推しを返す"""
        text = f"{snippet['title']}\n{snippet.get('description', '')}"
        return [name for name, pattern in self.patterns.items() if pattern.search(text)]
