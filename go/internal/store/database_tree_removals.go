package store

func RecordTreeRemoval(path string) error {
	_, err := submitDatabaseWrite("record tree removal", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("INSERT INTO pending_tree_removals(path, recorded_at) VALUES (?, unixepoch())", path)
		return struct{}{}, err
	})
	return err
}

func ListPendingTreeRemovals() ([]string, error) {
	c, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return schemaStrings(c, "SELECT path FROM pending_tree_removals ORDER BY recorded_at, path")
}

func ForgetTreeRemoval(path string) error {
	_, err := submitDatabaseWrite("forget tree removal", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("DELETE FROM pending_tree_removals WHERE path=?", path)
		return struct{}{}, err
	})
	return err
}
