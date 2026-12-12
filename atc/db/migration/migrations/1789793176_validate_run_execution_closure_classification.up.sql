-- The check 1789793174 replaced is validated here, in a transaction of its
-- own: VALIDATE CONSTRAINT reads the table under SHARE UPDATE EXCLUSIVE,
-- which readers and writers pass, where the ALTER that replaced the check
-- held it against everything. Every row passes: each satisfied the narrower
-- check before it.
ALTER TABLE pipeline_run_execution_closures
    VALIDATE CONSTRAINT pipeline_run_execution_closures_classification_check;
