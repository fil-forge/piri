package types

// ServiceLabel is the PDP service label a node writes to a fresh database:
// pdp_services.service_label, and the service column of the pdp_* tables that
// reference it.
const ServiceLabel = "forge"

// LegacyServiceLabel is the label Piri wrote before ServiceLabel. Databases
// created then still hold it, and a node keeps using the label its database
// holds, so it keeps finding its proof set.
const LegacyServiceLabel = "storacha"
