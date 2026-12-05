package jetbridge

// What this package's external tests (package jetbridge_test) need of its
// internal test fixtures.

// StepChannelTestURL and StepChannelTestAnchor are a step envelope URL and a
// trust anchor for its host: what a Config on the Job step runtime must carry
// before a step Job is built.
const StepChannelTestURL = stepChannelTestURL

var StepChannelTestAnchor = stepChannelTestAnchor
