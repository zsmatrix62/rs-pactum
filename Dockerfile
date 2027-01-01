FROM scratch
COPY --chown=10001:10001 etc/ /etc/
COPY --chown=10001:10001 usr/ /usr/
COPY --chown=10001:10001 --chmod=1777 run/pactum/ /run/pactum/
USER 10001:10001
EXPOSE 18080
ENTRYPOINT ["/usr/local/bin/pactum"]
CMD ["serve"]
