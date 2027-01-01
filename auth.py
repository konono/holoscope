#!/usr/bin/env python
# -*- coding: utf-8 -*-

"""Google カレンダーの認証をやり直す (credentials.json が必要)"""

from holoscope.config import ConfigLoader
from holoscope.token_manager import TokenManager

if __name__ == '__main__':
    TokenManager(ConfigLoader().config, token_type='google_calendar').authorize()
    print('Google の認証情報を保存しました')
