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
