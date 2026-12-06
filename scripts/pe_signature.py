"""Check that Authenticode signing preserved a reproduced Windows PE32+ image."""

import struct


def signature_fields(image):
    if len(image) < 64 or image[:2] != b"MZ":
        raise ValueError("Windows executable lacks a PE header")
    header = struct.unpack_from("<I", image, 60)[0]
    optional = header + 24
    if header < 64 or optional + 152 > len(image) or image[header:header + 4] != b"PE\0\0":
        raise ValueError("Windows executable lacks a complete PE32+ header")
    machine = struct.unpack_from("<H", image, header + 4)[0]
    optional_size = struct.unpack_from("<H", image, header + 20)[0]
    magic = struct.unpack_from("<H", image, optional)[0]
    directories = struct.unpack_from("<I", image, optional + 108)[0]
    if machine != 0x8664 or magic != 0x20B or not 152 <= optional_size <= len(image) - optional or directories < 5:
        raise ValueError("Windows release executables must be amd64 PE32+ with a certificate directory")
    return optional + 64, optional + 144


def verify_signing_delta(unsigned, signed):
    checksum, directory = signature_fields(unsigned)
    if signature_fields(signed) != (checksum, directory) or any(unsigned[directory:directory + 8]):
        raise ValueError("Signing requires the original unsigned Windows executable")
    certificate, size = struct.unpack_from("<II", signed, directory)
    padded_size = (len(unsigned) + 7) & ~7
    if (certificate != padded_size or size < 8 or size % 8 or certificate + size != len(signed)
            or any(signed[len(unsigned):certificate])):
        raise ValueError("Signing must append a bounded certificate table to the original PE image")
    if (signed[:checksum] != unsigned[:checksum]
            or signed[checksum + 4:directory] != unsigned[checksum + 4:directory]
            or memoryview(signed)[directory + 8:len(unsigned)] != memoryview(unsigned)[directory + 8:]):
        raise ValueError("Signing changed bytes outside the PE checksum and certificate directory")
