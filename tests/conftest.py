import pytest

from holoscope.datamodel import (AwsConfiguration, Configuration, GeneralConfiguration,
                                 GoogleCalendarConfiguration, HoloduleConfiguration)


@pytest.fixture
def config():
    return Configuration(
        aws=AwsConfiguration(),
        general=GeneralConfiguration(),
        holodule=HoloduleConfiguration(holomenbers=['猫又おかゆ']),
        google_calendar=GoogleCalendarConfiguration(calendar_id='cal'))


@pytest.fixture
def world(tmp_path):
    from test_web_runner import World
    return World(tmp_path / 'test.db')
