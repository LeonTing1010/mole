//go:build darwin && cgo

#import <CoreWLAN/CoreWLAN.h>

// Read the associated channel on the routed interface. No network scan,
// location permission or network name is required.
int moleRadio(const char *ifname, int *channel, int *band, int *width) {
    @autoreleasepool {
        CWWiFiClient *client = [CWWiFiClient sharedWiFiClient];
        NSString *name = [NSString stringWithUTF8String:ifname];
        NSArray *interfaces = [client interfaceNames];
        if (!interfaces || !name) return -1;
        if (![interfaces containsObject:name]) return 0;
        CWChannel *current = [[client interfaceWithName:name] wlanChannel];
        if (!current) return -1;
        *channel = (int)current.channelNumber;
        *band = (int)current.channelBand;
        *width = (int)current.channelWidth;
        return 1;
    }
}
