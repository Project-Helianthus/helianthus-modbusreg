## SunSpec storage setting readback

When a newer periodic observation of the same point reaches the registry
before a setting's readback, the setting uses that observation as evidence.
A matching value confirms the setting if received after dispatch completed.
A differing value reports a conflict if received after dispatch started.
Otherwise the setting remains acknowledged and unverified.
