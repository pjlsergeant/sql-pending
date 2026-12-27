CREATE DATABASE IF NOT EXISTS sqlp_test CHARACTER SET utf8mb4;
USE sqlp_test;
CREATE TABLE IF NOT EXISTS samples (id INT PRIMARY KEY, label VARCHAR(255), note BLOB) ENGINE=InnoDB;
DELETE FROM samples;
INSERT INTO samples VALUES
  (1, 'plain', NULL),
  (2, CONCAT('<script>alert(1)</script>', CHAR(27), '[2J'), X'FF00FE'),
  (3, CONCAT('C1', _utf8mb4 X'C29B', '31m'), 'ok');
-- A user with every privilege on the test schema: only the read-only
-- session stands between it and a write.
CREATE USER IF NOT EXISTS 'sqlp_rw'@'%' IDENTIFIED BY 'sqlp_rw_pw';
GRANT ALL PRIVILEGES ON `sqlp\_test`.* TO 'sqlp_rw'@'%';
CREATE USER IF NOT EXISTS 'sqlp_rw'@'localhost' IDENTIFIED BY 'sqlp_rw_pw';
GRANT ALL PRIVILEGES ON `sqlp\_test`.* TO 'sqlp_rw'@'localhost';
GRANT PROCESS ON *.* TO 'sqlp_rw'@'%';
GRANT PROCESS ON *.* TO 'sqlp_rw'@'localhost';
CREATE TABLE IF NOT EXISTS prices (category VARCHAR(20) PRIMARY KEY, price INT) ENGINE=InnoDB;
DELETE FROM prices;
INSERT INTO prices VALUES ('books', 100), ('toys', 50);
