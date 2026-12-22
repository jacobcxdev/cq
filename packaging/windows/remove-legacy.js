if (Session.DoAction("RemoveExistingProducts") != 1) {
    throw new Error("Unable to remove the patched CQ 0.53.5 installation.");
}
Session.Property("CQLegacyRemoved") = "1";
Session.Property("WIX_UPGRADE_DETECTED") = "";
