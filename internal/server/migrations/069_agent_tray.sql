-- The Windows tray icon (#146). hide_tray is the console's choice for the
-- agent: NULL keeps what the installation set (MSI property HIDETRAY), true
-- hides the icon, false shows it. tray_hidden is what the agent reports
-- (Windows agents 0.72 and newer; NULL: not reported).
ALTER TABLE agents ADD COLUMN IF NOT EXISTS hide_tray BOOLEAN;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS tray_hidden BOOLEAN;
