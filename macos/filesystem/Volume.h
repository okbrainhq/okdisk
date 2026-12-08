#pragma once

#import <FSKit/FSKit.h>
#include "session.h"

// Private volume interface shared by the module and the in-process callback test.
@interface OKDiskVolume : FSVolume <FSVolumeOperations, FSVolumeOpenCloseOperations, FSVolumeReadWriteOperations>
- (instancetype)initWithUUID:(NSUUID *)uuid record:(const struct okdisk_fskit_record *)record
                       error:(int *)error;
- (int)finish;
@end
