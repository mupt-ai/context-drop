-- Only a credential provisioned for this hire may run without a machine.
ALTER TABLE hires ADD COLUMN worker_credential uuid;
